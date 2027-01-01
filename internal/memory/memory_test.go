package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"blavingad/internal/llm"
	"blavingad/internal/store"
)

func TestSaveSearchAndDedupe(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := New(st, nil, "")
	ctx := context.Background()
	a, err := m.Save(ctx, Memory{Kind: "fact", Content: "Le site de Fold est déployé sur Cloudflare Workers"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := m.Save(ctx, Memory{Kind: "fact", Content: "Le site de Fold est déployé sur Cloudflare Workers"})
	if !b.Merged || b.ID != a.ID {
		t.Errorf("exact duplicate should merge: %+v", b)
	}
	m.Save(ctx, Memory{Kind: "preference", Subject: "Alice", Content: "Alice préfère le thé au café"})
	res := m.Search(ctx, "deploiement cloudflare", "", 5)
	if len(res) == 0 || res[0].ID != a.ID {
		t.Fatalf("accent-insensitive search failed: %+v", res)
	}
	if got := m.Search(ctx, "thé", "fact", 5); len(got) != 0 {
		t.Errorf("kind filter ignored: %+v", got)
	}
}

func TestEmbeddingFailureCircuitBreaker(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "temporary failure"}})
	}))
	defer srv.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := New(st, llm.New(srv.URL, ""), "fake-embed")
	for i := 0; i < 20; i++ {
		if got := m.embedTimeout(context.Background(), "quota is exhausted", time.Second); got != nil {
			t.Fatal("failed embedding returned a vector")
		}
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("embedding endpoint called %d times, want 3 before the circuit opens", got)
	}
	m.embedMu.Lock()
	m.embedRetryAt = time.Now().Add(-time.Second) // simulate the backoff expiring
	m.embedMu.Unlock()
	m.embedTimeout(context.Background(), "retry after cooldown", time.Second)
	if got := calls.Load(); got != 4 {
		t.Fatalf("embedding did not retry after cooldown: %d calls", got)
	}
}

func TestPermanentEmbeddingFailureOpensCircuitImmediately(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusPaymentRequired)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
			"message": "monthly included API usage is used up; resets 2027-01-01",
			"type":    "billing_api_budget_exhausted",
		}})
	}))
	defer srv.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := New(st, llm.New(srv.URL, ""), "fake-embed")
	for i := 0; i < 20; i++ {
		if got := m.embedTimeout(context.Background(), "quota is exhausted", time.Second); got != nil {
			t.Fatal("failed embedding returned a vector")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("permanent embedding failure called endpoint %d times, want exactly 1", got)
	}
	m.embedMu.Lock()
	retryIn := time.Until(m.embedRetryAt)
	m.embedMu.Unlock()
	if retryIn < 59*time.Minute || retryIn > time.Hour {
		t.Fatalf("permanent failure retry delay = %v, want about 1h", retryIn)
	}
}

func TestBackfillContinuesAfterIsolatedTransientFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// Non-permanent and below the three-failure circuit threshold.
			w.WriteHeader(http.StatusConflict)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": []float32{1, 0}}}})
	}))
	defer srv.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"first", "second", "third"} {
		if _, err := st.DB.Exec(`INSERT INTO memories(kind,content,created_at,updated_at) VALUES('fact',?,?,?)`, content, store.Now(), store.Now()); err != nil {
			t.Fatal(err)
		}
	}
	m := New(st, llm.New(srv.URL, ""), "fake-embed")
	m.Backfill(context.Background())
	if got := calls.Load(); got != 3 {
		t.Fatalf("backfill made %d calls after an isolated failure, want 3", got)
	}
	var embedded int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM memories WHERE embedding IS NOT NULL`).Scan(&embedded); err != nil {
		t.Fatal(err)
	}
	if embedded != 2 {
		t.Fatalf("backfill stored %d embeddings, want 2", embedded)
	}
}

func TestBackfillStopsAfterFirstFailureAndReportsRealCount(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	defer srv.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"first", "second", "third"} {
		if _, err := st.DB.Exec(`INSERT INTO memories(kind,content,created_at,updated_at) VALUES('fact',?,?,?)`, content, store.Now(), store.Now()); err != nil {
			t.Fatal(err)
		}
	}
	m := New(st, llm.New(srv.URL, ""), "fake-embed")
	m.Backfill(context.Background())
	if got := calls.Load(); got != 1 {
		t.Fatalf("failed backfill made %d embedding calls, want 1", got)
	}
	var embedded int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM memories WHERE embedding IS NOT NULL`).Scan(&embedded); err != nil {
		t.Fatal(err)
	}
	if embedded != 0 {
		t.Fatalf("failed backfill stored %d embeddings, want 0", embedded)
	}
}

func TestRunBackfillRetriesAfterProviderRecovery(t *testing.T) {
	var calls atomic.Int32
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": []float32{1, 0}}}})
	}))
	defer srv.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO memories(kind,content,created_at,updated_at) VALUES('fact','saved during the outage',?,?)`, store.Now(), store.Now()); err != nil {
		t.Fatal(err)
	}
	m := New(st, llm.New(srv.URL, ""), "fake-embed")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		m.RunBackfill(ctx, 10*time.Millisecond)
		close(done)
	}()
	// The first pass opens the permanent-failure circuit. Recovery must not
	// require a process restart or a new memory write.
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.embedMu.Lock()
		retryAt := m.embedRetryAt
		m.embedMu.Unlock()
		if retryAt.After(time.Now().Add(59 * time.Minute)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first backfill did not open the permanent-failure circuit; calls=%d", calls.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("first backfill made %d calls, want 1", got)
	}
	m.embedMu.Lock()
	m.embedRetryAt = time.Now().Add(-time.Second)
	m.embedMu.Unlock()
	healthy.Store(true)
	deadline = time.Now().Add(2 * time.Second)
	for {
		var embedded int
		if err := st.DB.QueryRow(`SELECT COUNT(*) FROM memories WHERE embedding IS NOT NULL`).Scan(&embedded); err != nil {
			t.Fatal(err)
		}
		if embedded == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hourly backfill did not retry after the provider recovered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("backfill loop did not stop on context cancellation")
	}
}

func TestEmbeddingSuccessResetsCircuitBreaker(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			// Non-permanent 409: the LLM client does not retry it internally.
			w.WriteHeader(http.StatusConflict)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": []float32{1, 0}}}})
	}))
	defer srv.Close()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := New(st, llm.New(srv.URL, ""), "fake-embed")
	for i := 0; i < 3; i++ {
		m.embedTimeout(context.Background(), "failure", time.Second)
		m.embedMu.Lock()
		m.embedRetryAt = time.Time{}
		m.embedMu.Unlock()
	}
	fail.Store(false)
	if got := m.embedTimeout(context.Background(), "provider recovered", time.Second); len(got) != 2 {
		t.Fatalf("recovered provider returned %v", got)
	}
	m.embedMu.Lock()
	failures, retryAt := m.embedFailures, m.embedRetryAt
	m.embedMu.Unlock()
	if failures != 0 || !retryAt.IsZero() {
		t.Fatalf("success did not reset circuit: failures=%d retryAt=%v", failures, retryAt)
	}
}

func TestPersonNotes(t *testing.T) {
	st, _ := store.Open(t.TempDir())
	m := New(st, nil, "")
	m.UpsertPerson(Person{SlackID: "U1", Name: "alice"})
	m.AppendPersonNote("U1", "aime Go")
	m.AppendPersonNote("U1", "aime Go")
	p, _ := m.GetPerson("U1")
	if p.Notes != "- aime Go" {
		t.Errorf("notes = %q", p.Notes)
	}
}
