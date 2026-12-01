package acp

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequestFrom_ListsEachPathOnce(t *testing.T) {
	params := []byte(`{"toolCall":{"kind":"edit","locations":[{"path":"/w/a.go"},{"path":"/w/b.go"}],"rawInput":{"file_path":"/w/a.go","path":"/w/b.go","notebook_path":"/w/c.ipynb"}}}`)

	r := requestFrom(params)

	assert.Equal(t, []string{"/w/a.go", "/w/b.go", "/w/c.ipynb"}, r.Paths)
}
