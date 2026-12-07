package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap/zaptest"
)

func TestAuthPathServesMode(t *testing.T) {
	for _, mode := range []AuthMode{AuthNone, AuthAPIKey, AuthOIDC} {
		srv := httptest.NewServer(newRouter(Config{Auth: mode}, nil, zaptest.NewLogger(t).Sugar()))
		resp, err := http.Get(srv.URL + AuthPath)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]string
		err = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || body["mode"] != mode.String() {
			t.Errorf("%s: got %d %v", mode, resp.StatusCode, body)
		}
	}
}
