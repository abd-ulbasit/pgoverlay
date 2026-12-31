package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/abd-ulbasit/pgoverlay/internal/registry"
)

func restoreRequest() CreateSourceRequest {
	return CreateSourceRequest{Name: "prod", Via: "restore", PGVersion: "17", Image: "pg17-pgbackrest",
		RestoreCommand: "pgbackrest restore", RestoreEnv: map[string]string{"REPO_KEY": "s3cr3t-value"}}
}

func TestCreateRestoreSource(t *testing.T) {
	ts, _ := newTestServer(t)
	code, body := do(t, ts, testToken, "POST", "/v1/sources", restoreRequest())
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	got := mustUnmarshal[Source](t, body)
	if got.Via != "restore" || got.Host != "" || got.Port != 0 || got.User != "postgres" ||
		got.Database != "postgres" || got.RestoreCommand != "pgbackrest restore" {
		t.Fatalf("source = %+v", got)
	}
	_, list := do(t, ts, testToken, "GET", "/v1/sources", nil)
	code, refreshed := do(t, ts, testToken, "POST", "/v1/sources/prod/refresh",
		RefreshSourceRequest{RestoreEnv: map[string]string{"REPO_KEY": "s3cr3t-value"}})
	if code != http.StatusOK {
		t.Fatalf("refresh: %d %s", code, refreshed)
	}
	for _, b := range [][]byte{body, list, refreshed} {
		if strings.Contains(string(b), "s3cr3t-value") || strings.Contains(string(b), "restore_env") {
			t.Fatalf("response returns the environment: %s", b)
		}
	}
}

func TestRestoreRequestsRefused(t *testing.T) {
	ts, _ := newTestServer(t)
	addSource(t, ts)
	change := func(f func(*CreateSourceRequest)) CreateSourceRequest {
		req := restoreRequest()
		f(&req)
		return req
	}
	basebackup := CreateSourceRequest{Name: "b", Host: "db", PGVersion: "17", Password: "pw"}
	withCommand, withEnv := basebackup, basebackup
	withCommand.RestoreCommand = "restore.sh"
	withEnv.RestoreEnv = map[string]string{"A": "b"}
	for name, tc := range map[string]struct {
		path string
		req  any
		want string
	}{
		"host":            {"/v1/sources", change(func(r *CreateSourceRequest) { r.Host = "db" }), "no source server"},
		"password":        {"/v1/sources", change(func(r *CreateSourceRequest) { r.Password = "pw" }), "no source server"},
		"no image":        {"/v1/sources", change(func(r *CreateSourceRequest) { r.Image = "" }), "needs an image"},
		"no name":         {"/v1/sources", change(func(r *CreateSourceRequest) { r.Name = "" }), "name is required"},
		"command":         {"/v1/sources", withCommand, "restore command"},
		"env":             {"/v1/sources", withEnv, "environment"},
		"unknown via":     {"/v1/sources", change(func(r *CreateSourceRequest) { r.Via, r.Host = "rsync", "db" }), `\"restore\"`},
		"refresh env":     {"/v1/sources/main/refresh", RefreshSourceRequest{RestoreEnv: map[string]string{"A": "b"}}, "not restored from a backup"},
		"basebackup host": {"/v1/sources", CreateSourceRequest{Name: "c"}, "name and host are required"},
	} {
		t.Run(name, func(t *testing.T) {
			code, body := do(t, ts, testToken, "POST", tc.path, tc.req)
			if code != http.StatusBadRequest || !strings.Contains(string(body), tc.want) {
				t.Fatalf("%d %s, want 400 mentioning %q", code, body, tc.want)
			}
		})
	}
}

func TestSourceJSONShowsRestoreFields(t *testing.T) {
	got := sourceJSON(&registry.Source{RestoreCommand: "restore.sh", RestoredTo: "2026-12-31T12:00:00Z"})
	if got.RestoreCommand != "restore.sh" || got.RestoredTo != "2026-12-31T12:00:00Z" {
		t.Fatalf("source = %+v", got)
	}
}
