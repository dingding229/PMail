package http_server

import (
	"io"
	"net/http"
	"testing"

	"github.com/Jinnrry/pmail/config"
	"github.com/Jinnrry/pmail/services/setup/ssl"
)

func TestAdminTLSStatusPermissionAndShape(t *testing.T) {
	f := newAuthFixture(t)
	ssl.BeginCertificateSchedule(&config.Config{SSLType: config.SSLTypeDisabled}, nil)
	for _, tt := range []struct {
		name   string
		client *http.Client
		status int
	}{
		{"anonymous", f.server.Client(), 401},
		{"member", f.login(t, "member", "initial-password"), 403},
		{"admin", f.login(t, "admin", "initial-password"), 200},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, err := tt.client.Get(f.server.URL + "/api/admin/tls-status")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != tt.status || res.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d headers=%v body=%s err=%v", res.StatusCode, res.Header, body, err)
			}
			if tt.status == 200 && string(body) != `{"errorNo":0,"errorMsg":"","data":{"mode":"disabled","state":"disabled","names":[],"not_after":null,"failed":[],"checked_at":null,"next_retry_at":null}}` {
				t.Fatalf("unexpected shape: %s", body)
			}
		})
	}
}
