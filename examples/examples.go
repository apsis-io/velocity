// Package examples holds four worked scenarios, each a small real system
// task where several velocity packages chain naturally. They are the bridge
// between the per-package READMEs and an application: not "here is View",
// but "here is a pipeline, a sharded state machine, a resilient client, a
// reconciling controller".
//
// Like the recipes package, this is compiled on every build, vetted by
// velocityvet on every just lint, and executed by examples_test.go — a
// scenario cannot rot into code that does not run. Read the doc comments
// top-down: each says what the scenario teaches and where the interesting
// lines are.
package examples
