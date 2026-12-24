package spanend_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/apsis-io/velocity/analysis/spanend"
)

func TestAnalyzer(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), spanend.Analyzer, "spanend")
}
