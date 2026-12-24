package examples

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/teleos"
	"github.com/apsis-io/velocity/xray"
)

// Scenario: a Kubernetes-operator-style reconciler. Desired state is a pure
// function of the observation; effects are data ("set this configmap",
// "scale to N"), applied by the controller's own hands; and the loop stops
// making progress only in diagnosed, bounded ways. Anyone who has written a
// controller loop will recognize the shape — minus the mistakes: no timers
// deciding what a diagnosis means, no hidden retry-until-converged, and a
// span per pass so every reconcile is observable.
//
// Packages chained: teleos (the plan and the pass machine) + ownership
// (the world is an Owner — effects mutate through a checked write borrow,
// so no other goroutine can race the apply) + xray (one span per pass,
// durations into a histogram via WithObserver).
//
// The drift: the cluster's configmap is one revision behind and the replica
// count is wrong. Reconciling converges in a handful of passes; the report
// says so instead of the loop guessing.

// clusterState is the observed world the controller reconciles.
type clusterState struct {
	configRevision string
	replicas       int
}

// reconcileActions are the effects the plan's stages may ask for.
const (
	actSetConfig = "SET_CONFIGMAP"
	actScale     = "SCALE_REPLICAS"
)

// desiredCluster is the spec the controller drives toward.
func desiredCluster() clusterState { return clusterState{configRevision: "v2", replicas: 5} }

// controllerPlan builds the ordered stages. A stage's Check reads the
// observation and reports the effects that would move it toward spec.
func controllerPlan() []teleos.Stage[clusterState, string] {
	spec := desiredCluster()

	return []teleos.Stage[clusterState, string]{
		{Name: "configmap", Check: teleos.Rule(
			func(s clusterState) bool { return s.configRevision == spec.configRevision },
			func(s clusterState) []string {
				if s.configRevision != spec.configRevision {
					return []string{actSetConfig}
				}

				return nil
			},
		)},
		{Name: "replicas", Check: teleos.Rule(
			func(s clusterState) bool { return s.replicas == spec.replicas },
			func(s clusterState) []string {
				if s.replicas != spec.replicas {
					return []string{actScale}
				}

				return nil
			},
		)},
	}
}

// applyEffect is the controller's hands: each effect mutates the owned world
// through a checked write, so the apply cannot race a concurrent reader.
func applyEffect(w *ownership.Owner[clusterState], effect string) error {
	spec := desiredCluster()

	_, err := w.Mutate(func(s *clusterState) (struct{}, error) {
		switch effect {
		case actSetConfig:
			s.configRevision = spec.configRevision
		case actScale:
			s.replicas = spec.replicas
		default:
			return zeroCluster(), fmt.Errorf("examples: unknown effect %q", effect)
		}

		return zeroCluster(), nil
	})

	return err
}

func zeroCluster() struct{} { return struct{}{} }

// ReconcileResult is what the scenario reports back.
type ReconcileResult struct {
	Passes  int
	Effects int
	Status  teleos.Status
}

// Reconcile drives the loop to convergence with one span per pass.
func Reconcile(ctx context.Context, sink *xray.RingSink) (ReconcileResult, error) {
	engine, err := teleos.New(teleos.Config[clusterState, string]{
		Plan:      controllerPlan(),
		EffectKey: func(e string) string { return e },
	})
	if err != nil {
		return ReconcileResult{}, err
	}

	world := ownership.Own(clusterState{configRevision: "v1", replicas: 2}) // drifted
	defer func() { _ = world.Close() }()

	histogram := xray.NewRegistry().HistogramVec(
		"reconcile_pass_seconds", "Per-pass reconcile duration", nil, "result")

	tracer := xray.NewTracer(
		xray.WithSink(sink),
		xray.WithObserver(func(name string, d time.Duration, _ error) {
			histogram.With(name).Observe(d.Seconds())
		}),
	)

	result := ReconcileResult{}

	for pass := 0; ; pass++ {
		_, sp := tracer.Start(ctx, "reconcile", xray.Int("pass", pass))

		result.Passes++

		report := engine.Step(observe(world))

		switch report.Status {
		case teleos.Converged:
			result.Status = teleos.Converged

			sp.SetError(nil)
			sp.End()

			return result, nil
		case teleos.Frontier:
			for _, effect := range report.Want {
				result.Effects++

				if err := applyEffect(world, effect); err != nil {
					sp.SetError(err)
					sp.End()

					return result, err
				}
			}

		default:
			err := fmt.Errorf("examples: controller %v after %d passes", report.Status, result.Passes)
			sp.SetError(err)
			sp.End()

			return result, err
		}

		sp.End()

		if pass > 64 {
			return result, errors.New("examples: reconcile did not converge")
		}
	}
}

// observe reads the world for one pass. In real code this would call the
// API server; here the owned value is the cluster. A scoped View returns a
// shallow copy — no clone policy needed for a struct of value fields.
func observe(w *ownership.Owner[clusterState]) clusterState {
	s, err := w.View(func(s clusterState) (clusterState, error) { return s, nil })
	if err != nil {
		return clusterState{}
	}

	return s
}
