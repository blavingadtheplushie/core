package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Mistral 5 Flash rejects temperature unless it is exactly 1.0: sampling is
// controlled by reasoning_effort. Omit our configured temperature entirely.
func TestMistral5FlashOmitsTemperature(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"pong"}}]}`))
	}))
	defer srv.Close()
	temp := 0.4
	_, err := New(srv.URL, "key").Chat(context.Background(), Request{
		Model: "mistral-5-flash", Temperature: &temp,
		Messages: []Message{{Role: "user", Content: "ping"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := body["temperature"]; ok {
		t.Errorf("temperature must be omitted for mistral-5-flash, got %v", value)
	}
}

func TestHTTPErrorPermanent(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusUnauthorized, `{"error":"bad key"}`, true},
		{http.StatusPaymentRequired, `{"error":{"type":"insufficient_funds"}}`, true},
		{http.StatusForbidden, `{"error":"scope"}`, true},
		{http.StatusNotFound, `{"error":"unknown model"}`, true},
		{http.StatusBadRequest, `{"error":"bad request"}`, true},
		{http.StatusRequestTimeout, `{"error":"timeout"}`, false},
		{http.StatusConflict, `{"error":"conflict"}`, false},
		{http.StatusTooManyRequests, `{"error":"insufficient_quota"}`, true},
		{http.StatusTooManyRequests, `{"error":"Too many requests"}`, false},
		{http.StatusInternalServerError, `{"error":"oops"}`, false},
	} {
		e := &HTTPError{StatusCode: tc.status, Body: tc.body}
		if got := e.Permanent(); got != tc.want {
			t.Errorf("status %d body %s: Permanent() = %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestRequestHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "key")
	c.Headers = map[string]string{"X-Snowflake-Authorization-Token-Type": "PROGRAMMATIC_ACCESS_TOKEN"}
	if _, err := c.Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"Accept": "application/json", "Content-Type": "application/json", "Authorization": "Bearer key",
		"X-Snowflake-Authorization-Token-Type": "PROGRAMMATIC_ACCESS_TOKEN",
	} {
		if got.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, got.Get(k), want)
		}
	}
}

func TestAlternativeContentShapes(t *testing.T) {
	cases := map[string]string{
		`{"choices":[{"message":{"role":"assistant","content":null,"content_list":[{"type":"text","text":"from content_list"}]}}]}`:          "from content_list",
		`{"choices":[{"message":{"role":"assistant","content":[{"type":"reasoning","text":"hmm"},{"type":"output_text","text":"parts"}]}}]}`: "parts",
		`{"choices":[{"text":"legacy text","message":{"role":"assistant"}}]}`:                                                                "legacy text",
		`{"choices":[{"message":{"role":"assistant","content":"","refusal":"I can't help with that"}}]}`:                                     "🙅 I can't help with that",
	}
	for body, want := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		res, err := New(srv.URL, "").Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}})
		srv.Close()
		if err != nil || res.Message.Content != want {
			t.Errorf("%s → %q, %v (want %q)", body[:40], res.Message.Content, err, want)
		}
		if res != nil && res.Raw == "" {
			t.Error("raw body must be kept for diagnosis")
		}
	}
}

// Mistral serves GLM 5.4 with the reasoning inside the content array as
// "thinking" parts (no reasoning_content field): the text must be kept and
// the thinking surfaced as native reasoning.
func TestThinkingPartsInContent(t *testing.T) {
	body := `{"choices":[{"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"The user says hi."}],"closed":true},{"type":"text","text":"hello!"}]},"finish_reason":"stop"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
	defer srv.Close()
	res, err := New(srv.URL, "").Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Message.Content != "hello!" {
		t.Errorf("content = %q, want %q", res.Message.Content, "hello!")
	}
	if res.Reasoning != "The user says hi." {
		t.Errorf("reasoning = %q, want the thinking parts", res.Reasoning)
	}
}

// A model without vision must not kill the run: images are stripped and the
// request retried once.
func TestChatImageDisabledDegrades(t *testing.T) {
	calls := 0
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &lastBody)
		if calls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"object":"error","message":"Image input is not enabled for this model","type":"invalid_request_invalid_args","code":"3051"}`))
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok without images"}}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "key")
	img := Image{MediaType: "image/png", Data: "aGk="}
	res, err := c.Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: "user", Content: "look at this", Images: []Image{img}}}})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 calls (retry after stripping), got %d", calls)
	}
	if res.Message.Content != "ok without images" {
		t.Errorf("content = %q", res.Message.Content)
	}
	msgs := lastBody["messages"].([]any)
	first := msgs[0].(map[string]any)
	if _, isParts := first["content"].([]any); isParts {
		t.Errorf("retry must send plain text content, got %v", first["content"])
	}
	if !strings.Contains(fmt.Sprint(first["content"]), "no vision") {
		t.Errorf("retry must note the missing images, got %v", first["content"])
	}
}
