package examples_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/apsis-io/velocity/examples"
	"github.com/apsis-io/velocity/mem"
	"github.com/apsis-io/velocity/xray"
)

// Every scenario runs, so a refactor that breaks one is a red build — and
// velocityvet vets the handles they hold.

func TestFillPipelineProducesTheFilledBuffer(t *testing.T) {
	frozen, err := examples.FillPipeline(context.Background(), 4)
	if err != nil {
		t.Fatal(err)
	}

	defer frozen.Close()

	if _, err = frozen.View(func(ro mem.RO) (mem.RO, error) {
		if ro.Len() != 4*4096 {
			t.Errorf("published len = %d, want %d", ro.Len(), 4*4096)
		}

		if ro.At(0) == 0 {
			t.Error("first byte never filled")
		}

		return ro, nil
	}); err != nil {
		t.Fatal(err)
	}

	if err != nil {
		t.Fatal(err)
	}
}

func TestStageBuildingsConvergesEveryFootprint(t *testing.T) {
	footprints := [][]examples.ChunkPos{
		{{0, 0}, {0, 1}},
		{{2, 2}, {2, 3}, {3, 2}},
	}

	built, err := examples.StageBuildings(context.Background(), footprints)
	if err != nil {
		t.Fatal(err)
	}

	if built != len(footprints) {
		t.Fatalf("built = %d, want %d", built, len(footprints))
	}
}

func TestClientFetchCoalescesHedgesAndTraces(t *testing.T) {
	sink := xray.NewRingSink(16)

	client := examples.NewClient(sink, map[string]examples.HostConfig{
		"fast.example": {},
		"slow.example": {Slow: true},
	})

	for _, host := range []string{"fast.example", "slow.example"} {
		for range 3 {
			h, err := client.Fetch(context.Background(), host)
			if err != nil {
				t.Fatalf("Fetch(%s): %v", host, err)
			}

			body, err := h.View(func(body string) (string, error) { return body, nil })
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(body, host) {
				t.Errorf("body = %q, want the host echoed", body)
			}

			h.Release()
		}
	}

	// A burst on one host: eight concurrent callers, one coalesced round.
	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			h, err := client.Fetch(context.Background(), "slow.example")
			if err != nil {
				t.Error(err)

				return
			}

			h.Release()
		})
	}

	wg.Wait()

	// The slow host's primary arm lost the hedge; its body was disposed.
	if got := examples.HedgeLosers(); got == 0 {
		t.Error("no losing hedge value was ever disposed")
	}

	// And the fetches left traces behind.
	if sink.Len() == 0 {
		t.Error("no spans were recorded")
	}
}

func TestReconcileConverges(t *testing.T) {
	sink := xray.NewRingSink(16)

	result, err := examples.Reconcile(context.Background(), sink)
	if err != nil {
		t.Fatal(err)
	}

	if result.Status.String() != "converged" {
		t.Fatalf("final status = %v", result.Status)
	}

	if result.Effects == 0 {
		t.Error("converged without ever applying an effect")
	}

	if sink.Len() < result.Passes {
		t.Errorf("spans = %d for %d passes", sink.Len(), result.Passes)
	}
}
