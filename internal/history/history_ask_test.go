package history_test

import (
	"testing"

	"github.com/afplana/delegate/internal/history"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSummarize_AsksAreNotWorkerRuns(t *testing.T) {
	runs := []history.Run{
		{ID: "a", Profile: "p", Status: "ok"},
		{ID: "b", Profile: "p", Status: "ok", Kind: "ask"},
		{ID: "c", Profile: "only-asks", Status: "ok", Kind: "ask"},
	}

	got := history.Summarize(runs)

	require.Len(t, got, 1)
	assert.Equal(t, "p", got[0].Profile)
	assert.Equal(t, 1, got[0].Runs)
}
