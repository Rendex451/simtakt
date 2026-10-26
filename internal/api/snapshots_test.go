package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/snapshot"
)

type fakeSnapshots struct {
	instanceID, name, description string
	actor                         instance.Actor
	err                           error
	list                          []snapshot.Metadata
}

func (f *fakeSnapshots) Create(_ context.Context, instanceID, name, description string, a instance.Actor) (snapshot.Metadata, error) {
	f.instanceID, f.name, f.description, f.actor = instanceID, name, description, a
	return snapshot.Metadata{SnapshotID: "0123456789ab", HasScene: true}, f.err
}
func (f *fakeSnapshots) List(context.Context) ([]snapshot.Metadata, error) { return f.list, f.err }
func (f *fakeSnapshots) Get(_ context.Context, sid string) (snapshot.Metadata, error) {
	return snapshot.Metadata{SnapshotID: sid, Name: "v1-baseline", Instance: snapshot.InstanceMetadata{Env: "dev", ScriptPath: snapshot.ScriptPath},
		Assets: []string{"g1_29dof/"}}, f.err
}
func (f *fakeSnapshots) Delete(_ context.Context, _ string, a instance.Actor) error {
	f.actor = a
	return f.err
}

func TestCreateSnapshot(t *testing.T) {
	s := newInstancesServer(t)
	// Снимок делает любой вошедший пользователь, в том числе без права dev.
	code, body := s.do(t, "POST", "/instances/a1b2c3d4/snapshot", s.devProd, `{"name":"v1-baseline","description":"d"}`)
	if code != http.StatusCreated || body != `{"has_scene":true,"snapshot_id":"0123456789ab","status":"ok"}`+"\n" {
		t.Fatalf("POST snapshot = %d %s", code, body)
	}
	if s.snaps.instanceID != "a1b2c3d4" || s.snaps.name != "v1-baseline" || s.snaps.description != "d" || s.snaps.actor.Username != "prod1" {
		t.Errorf("Create called with %+v", s.snaps)
	}
	if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/snapshot", s.dev, ""); code != http.StatusCreated {
		t.Errorf("POST snapshot without body = %d, want 201", code)
	}
	if code, _ := s.do(t, "POST", "/instances/a1b2c3d4/snapshot", s.dev, "{"); code != http.StatusBadRequest {
		t.Errorf("POST snapshot with bad json = %d, want 400", code)
	}
}

func TestSnapshotErrors(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: x", snapshot.ErrNotFound), http.StatusNotFound},
		{fmt.Errorf("%w: x", snapshot.ErrInvalidID), http.StatusBadRequest},
		{snapshot.ErrForbidden, http.StatusForbidden},
		{fmt.Errorf("%w: a1b2c3d4", instance.ErrNotFound), http.StatusNotFound},
		{fmt.Errorf("%w: a1b2c3d4", instance.ErrNotRunning), http.StatusConflict},
		{errors.New("s3 is down"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			s := newInstancesServer(t)
			s.snaps.err = tt.err
			for _, req := range []struct{ method, path, body string }{
				{"POST", "/instances/a1b2c3d4/snapshot", `{}`},
				{"GET", "/snapshots/0123456789ab", ""},
				{"DELETE", "/snapshots/0123456789ab", ""},
			} {
				if code, body := s.do(t, req.method, req.path, s.dev, req.body); code != tt.want {
					t.Errorf("%s %s = %d %s, want %d", req.method, req.path, code, body, tt.want)
				}
			}
		})
	}
}

func TestListGetDeleteSnapshots(t *testing.T) {
	s := newInstancesServer(t)
	s.snaps.list = []snapshot.Metadata{}
	if code, body := s.do(t, "GET", "/snapshots", s.dev, ""); code != http.StatusOK || body != `{"snapshots":[]}`+"\n" {
		t.Errorf("GET /snapshots = %d %s", code, body)
	}
	code, body := s.do(t, "GET", "/snapshots/0123456789ab", s.dev, "")
	want := `{"snapshot_id":"0123456789ab","name":"v1-baseline","description":"","created_at":0,"has_scene":false,` +
		`"isaac_sim_version":"","instance":{"env":"dev","script_path":"/workspace/scripts/scene_server.py"},` +
		`"instance_id":"","owner":"","image":"","assets":["g1_29dof/"],"size_bytes":0}`
	if code != http.StatusOK || body != want+"\n" {
		t.Errorf("GET /snapshots/{sid} = %d %s", code, body)
	}
	if code, body := s.do(t, "DELETE", "/snapshots/0123456789ab", s.admin, ""); code != http.StatusNoContent || body != "" {
		t.Errorf("DELETE = %d %q, want 204", code, body)
	}
	if !s.snaps.actor.Admin || s.snaps.actor.Username != "admin" {
		t.Errorf("Delete actor = %+v", s.snaps.actor)
	}
}
