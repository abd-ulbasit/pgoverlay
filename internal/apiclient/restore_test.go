package apiclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abd-ulbasit/pgoverlay/internal/api"
)

func TestRefreshSourceSendsRestoreEnv(t *testing.T) {
	var body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = strings.TrimSpace(string(b))
		w.Write([]byte("{}"))
	}))
	defer ts.Close()
	_, err := New(ts.URL, "tok").RefreshSource(context.Background(), "prod",
		api.RefreshSourceRequest{RestoreEnv: map[string]string{"REPO_KEY": "k"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"password":"","restore_env":{"REPO_KEY":"k"}}`; body != want {
		t.Fatalf("sent %s, want %s", body, want)
	}
}
