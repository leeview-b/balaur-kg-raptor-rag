package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRequireAPIKey covers the static-bearer perimeter: the health probe stays
// open, a correct key passes through, and a missing/wrong key is rejected 401.
func TestRequireAPIKey(t *testing.T) {
	const key = "s3cret-key"
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := requireAPIKey(key, next)

	cases := []struct {
		name       string
		path       string
		authHeader string
		want       int
	}{
		{"health is unauthenticated", "/api/health", "", http.StatusOK},
		{"valid key passes", "/api/graph/stats", "Bearer " + key, http.StatusOK},
		{"missing header rejected", "/api/graph/stats", "", http.StatusUnauthorized},
		{"wrong key rejected", "/api/graph/stats", "Bearer nope", http.StatusUnauthorized},
		{"bare key without scheme rejected", "/api/graph/stats", key, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}
