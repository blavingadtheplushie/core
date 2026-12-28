package selfupdate

import (
	"strings"
	"testing"
)

func TestTestFailuresSurfacesActionableGoTestLines(t *testing.T) {
	log := `$ gofmt -l .
internal/agent/router.go
$ go test ./...
ok  	blavingad/internal/agent	(cached)
--- FAIL: TestEmbeddingSuccessResetsCircuitBreaker (40.02s)
    memory_test.go:155: recovered provider returned []
FAIL
FAIL	blavingad/internal/memory	44.098s
FAIL
`
	failures := testFailures(log)
	joined := strings.Join(failures, "; ")
	for _, want := range []string{"--- FAIL: TestEmbeddingSuccessResetsCircuitBreaker", "FAIL\tblavingad/internal/memory"} {
		if !strings.Contains(joined, want) {
			t.Errorf("failures %q do not contain %q", joined, want)
		}
	}
	if strings.Contains(joined, "gofmt") || strings.Contains(joined, "ok  ") {
		t.Errorf("cosmetic/successful output leaked into failures: %q", joined)
	}
	if got := testFailures("ok\tblavingad/internal/memory\t1.2s"); len(got) != 0 {
		t.Errorf("passing test output produced failures: %v", got)
	}
}
