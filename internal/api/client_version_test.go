package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientViewContractMismatchFails(t *testing.T) {
	for _, body := range []string{`{"contract_version":4}`, `{"contract_version":6}`, `{"contract_version":"5"}`, `{}`} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			client, err := NewClient(ClientConfig{BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.AttentionView(t.Context())
			if !errors.Is(err, ErrViewContractMismatch) {
				t.Fatalf("AttentionView error = %v, want unsupported view contract version", err)
			}
		})
	}
}
