package benchmarks_test

import (
	"bufio"
	"context"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The numbers in benchmarks/README.md are hand-maintained, which is why a code
// change in another module can silently invalidate them: three claims were
// stale on 2026-09-25 and none of us knew, because nothing failed - the table
// just stopped describing the code. This file is the guard for that.
//
// It runs the benchmarks the README publishes, takes the median of three
// samples, and fails when the published median for a named benchmark is off
// by more than driftTolerance.
//
// SCOPE, deliberately narrow: the published table says "Indicative only -
// measured on one machine, not authoritative", so this is a DRIFT guard and
// not a regression suite. It answers "does the table still describe this
// code", never "is this code faster than that one".

// driftTolerance is the band a published number must fall in to count as
// still describing the code. 15% is well inside the run-to-run noise of the
// median on an otherwise idle machine and well outside the ~31% the stale Map
// figure was found at; if a real regression lands inside this band, the
// benchmark comparison tables are the wrong instrument to catch it anyway.
//
// A constant with this comment rather than a magic number, so that loosening
// it later has to say why.
const driftTolerance = 0.15

// driftRatios: the published relationships between arms, transcribed from
// benchmarks/README.md's Results tables. Ratios, not absolute nanoseconds,
// because the guard runs wherever CI runs — a runner whose CPU differs from
// the machine the tables were measured on would fail every absolute check
// while the code sits still, which is the instrument lying twice.
// Machine-independent is the point: both arms of a ratio scale together
// with the hardware, so the ratio only moves when the CODE moves, which is
// the drift this test exists to catch.
//
// THE CONSTANTS ARE A COPY, and the copy is the weak half: nothing here
// fails when the README changes and this file does not. The remedy is
// procedural and costs one line: any commit that re-measures the tables
// updates these ratios in the same commit.
var driftRatios = []struct {
	name        string
	numerator   string // "Benchmark/Subkey"
	denominator string // "Benchmark/Subkey"
	ratio       float64
}{
	// Deliberately absent: the Map 1024 velocity-over-conc ratio. It is
	// 1.32 on a 4-core host and 1.87 on a 2-core runner with both pools
	// pinned to 8 workers — the two implementations have genuinely
	// different core-scaling curves, so the ratio is shaped by the
	// environment no matter how the arms are matched, and an environment
	// band would be wide enough to never catch real drift. The Map row
	// stays indicative-only in the README; velocity Map's own regression
	// is the root module's benchmark's job.
	{
		name:        "Gather: velocity Unlimited over errgroup",
		numerator:   "BenchmarkAsyncGather/velocity/unlimited",
		denominator: "BenchmarkAsyncGather/errgroup/preallocated-source-order",
		ratio:       4024.0 / 3447.0,
	},
	{
		name:        "Gather: Limited(4) over Unlimited",
		numerator:   "BenchmarkAsyncGatherVelocityLimited",
		denominator: "BenchmarkAsyncGather/velocity/unlimited",
		ratio:       5872.0 / 4024.0,
	},
	{
		name:        "ErrGroup: velocity over errgroup, unlimited",
		numerator:   "BenchmarkErrGroup/velocity/unlimited",
		denominator: "BenchmarkErrGroup/errgroup/unlimited",
		ratio:       3610.0 / 3120.0,
	},
}

// TestPublishedNumbersHaveNotDrifted re-runs the benchmarks behind the
// published ratios and checks each relationship against the copy above.
//
// Skipped under -short, and skipped when a go build of the module fails: a
// tree that does not build produces no numbers, and instrument-broken must
// not read as drift.
func TestPublishedNumbersHaveNotDrifted(t *testing.T) {
	if testing.Short() {
		t.Skip("drift check runs the real benchmarks; -short skips it")
	}

	// A local instrument, deliberately: on shared CI runners the medians
	// swing past any meaningful band between two consecutive runs of the
	// same infrastructure (the ErrGroup ratio measured 1.16 and then 1.53
	// — a 32% swing with the code untouched). A guard that fires on noise
	// trains people to ignore it. Run it where the tables were measured,
	// via just bench-drift.
	if os.Getenv("GITHUB_ACTIONS") != "" {
		t.Skip("shared-runner medians swing past any band; the drift guard is local — just bench-drift")
	}

	if out, err := exec.Command("go", "build", "./...").CombinedOutput(); err != nil {
		t.Fatalf("the module does not build, so a drift reading would be fiction: %v\n%s", err, out)
	}

	// One pass collects every median the ratios need; each ratio re-runs
	// nothing.
	medians := map[string]float64{}

	unique := map[string]bool{}
	for _, dr := range driftRatios {
		unique[dr.numerator] = true
		unique[dr.denominator] = true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	for full := range unique {
		benchmark, subkey := splitFullName(full)

		t.Run(full, func(t *testing.T) {
			median := runBenchmarkMedian(t, ctx, benchmark, subkey)
			if median <= 0 {
				t.Fatalf("no measurement came back for %s - the filter matched nothing, which is instrument-broken, not a pass", full)
			}

			medians[full] = median
		})
	}

	for _, dr := range driftRatios {
		num, ok := medians[dr.numerator]
		if !ok || num <= 0 {
			t.Errorf("no median for %s - the ratio check cannot run", dr.numerator)

			continue
		}

		den, ok := medians[dr.denominator]
		if !ok || den <= 0 {
			t.Errorf("no median for %s - the ratio check cannot run", dr.denominator)

			continue
		}

		got := num / den

		delta := math.Abs(got-dr.ratio) / dr.ratio
		if delta > driftTolerance {
			t.Fatalf("%s: measured ratio %.3f (%.0f/%.0f) against a published %.3f - %.0f%% drift, past the %.0f%% band. Re-measure (go test -bench . -benchmem -count=5) and update the README tables and these ratios in the same commit.",
				dr.name, got, num, den, dr.ratio, delta*100, driftTolerance*100)
		}
	}
}

// splitFullName splits "Benchmark/Sub/Sub" into the benchmark pattern and
// the sub-key the median runner needs.
func splitFullName(full string) (benchmark, subkey string) {
	if at := strings.Index(full, "/"); at >= 0 {
		return full[:at], full[at+1:]
	}

	return full, ""
}

// runBenchmarkMedian runs one benchmark filtered to one sub-key and returns
// the median ns/op of three samples at a small fixed benchtime.
func runBenchmarkMedian(t *testing.T, ctx context.Context, benchmark, subkey string) float64 {
	t.Helper()

	// The pattern carries a $ anchor, so QuoteMeta is WRONG here - it would
	// escape the anchor into a literal and the filter would match nothing,
	// which is the instrument-broken arm this test refuses to read as drift.
	// The names below are literals from this package; nothing needs quoting.
	benchPattern := benchmark + "/" + subkey + "$"
	if subkey == "" {
		benchPattern = benchmark + "$"
	}

	cmd := exec.CommandContext(ctx, "go", "test", "./...", "-run", "^$",
		"-bench", benchPattern,
		"-benchtime", "500x", "-count", "3")

	cmd.Env = os.Environ()

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("benchmark run failed (instrument-broken is not drift): %v\n%s", err, out)
	}

	var samples []float64

	scanner := bufio.NewScanner(strings.NewReader(string(out)))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, subkey) || !strings.Contains(line, "ns/op") {
			continue
		}

		fields := strings.Fields(line)
		for i, f := range fields {
			if f == "ns/op" && i > 0 {
				v, convErr := strconv.ParseFloat(fields[i-1], 64)
				if convErr != nil {
					t.Fatalf("unparseable ns/op %q in %q - reading the instrument, not the code", fields[i-1], line)
				}

				samples = append(samples, v)
			}
		}
	}

	if len(samples) == 0 {
		t.Fatalf("the benchmark ran but printed no ns/op line for %s - the subkey or filter is wrong, which is instrument-broken, not a pass", subkey)
	}

	for i := 1; i < len(samples); i++ {
		for j := i; j > 0 && samples[j] < samples[j-1]; j-- {
			samples[j], samples[j-1] = samples[j-1], samples[j]
		}
	}

	return samples[len(samples)/2]
}
