package step

import (
	"path/filepath"
	"testing"

	"github.com/ruffel/pipeline"
	"github.com/ruffel/pipeline/pipelinetest"
)

func TestFolder_IsMadeOnceAndTakenBack(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "warehouse")
	node := pipeline.Effect("prepare", folder(dir))

	if r := pipelinetest.RunUndo(t, node); r.Err != nil {
		t.Fatal(r.Err)
	}

	if done, err := folder(dir).Check(t.Context(), nil); err != nil || done {
		t.Errorf("after the undo, Check says %v, %v", done, err)
	}

	if r := pipelinetest.RunStep(t, node); r.Err != nil {
		t.Fatal(r.Err)
	}

	if done, err := folder(dir).Check(t.Context(), nil); err != nil || !done {
		t.Errorf("after the run, Check says %v, %v", done, err)
	}
}
