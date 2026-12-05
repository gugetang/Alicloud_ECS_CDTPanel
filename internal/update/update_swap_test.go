package update

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeDocker is a minimal Docker Engine API server listening on a
// unix socket. It records every request and can be told to fail a
// given operation, so the swap sequence and the helper handoff can
// be tested without a real daemon.
type fakeDocker struct {
	t    *testing.T
	sock string
	srv  *http.Server

	mu    sync.Mutex
	calls []fakeCall
	// fail maps "METHOD /path" (no query) to the HTTP status to return.
	fail map[string]int
}

type fakeCall struct {
	method string
	uri    string // RequestURI, query included
	body   []byte
}

func newFakeDocker(t *testing.T) *fakeDocker {
	t.Helper()
	dir := t.TempDir()
	sock := filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	fd := &fakeDocker{t: t, sock: sock, fail: map[string]int{}}
	fd.srv = &http.Server{Handler: fd}
	go fd.srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { fd.srv.Close() })
	return fd
}

// client returns a dockerClient dialing the fake socket.
func (f *fakeDocker) client() *dockerClient {
	return newDockerClientForSocket(f.sock)
}

// withFakeSocket points runUpdate's client at the fake server.
func (f *fakeDocker) withFakeSocket(t *testing.T) {
	t.Helper()
	old := dockerSocketPath
	dockerSocketPath = f.sock
	t.Cleanup(func() { dockerSocketPath = old })
}

func (f *fakeDocker) op(r *http.Request) string {
	return r.Method + " " + r.URL.Path
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{method: r.Method, uri: r.URL.RequestURI(), body: body})
	f.mu.Unlock()
	if status, ok := f.fail[f.op(r)]; ok {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"fake failure"}`))
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/images/create":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"status\":\"Pulling\"}\n{\"status\":\"Pull complete\"}\n"))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/containers/") &&
		strings.HasSuffix(r.URL.Path, "/json"):
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(testAttrs())
	case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
		name := r.URL.Query().Get("name")
		id := "createdid"
		switch {
		case strings.HasSuffix(name, "-updating"):
			id = "newid"
		case strings.HasSuffix(name, "-swap"):
			id = "helperid"
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/containers/"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rename"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no such endpoint"}`))
	}
}

func (f *fakeDocker) uris() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, c.method+" "+c.uri)
	}
	return out
}

func (f *fakeDocker) createBodies() []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]interface{}
	for _, c := range f.calls {
		if c.method == http.MethodPost && strings.HasPrefix(c.uri, "/containers/create") {
			var body map[string]interface{}
			if err := json.Unmarshal(c.body, &body); err == nil {
				out = append(out, body)
			}
		}
	}
	return out
}

// testAttrs is the inspect payload of the running panel container.
func testAttrs() map[string]interface{} {
	return map[string]interface{}{
		"Id":   "abc123",
		"Name": "/Alicloud_ECS_CDTPanel",
		"Config": map[string]interface{}{
			"Env": []interface{}{
				"TZ=Asia/Shanghai",
				"CDT_VERSION=v3.1.5",
				"CDT_COMMIT_SHA=7c173892",
				"CDT_DATA_DIR=/data",
			},
			"Cmd":        []interface{}{"/app/cdt-server"},
			"Entrypoint": []interface{}{"/usr/local/bin/entrypoint.sh"},
		},
		"HostConfig": map[string]interface{}{
			"PortBindings": map[string]interface{}{
				"1999/tcp": []interface{}{
					map[string]interface{}{"HostIp": "", "HostPort": "1999"},
				},
			},
			"Binds": []interface{}{
				"/opt/data:/data:rw",
				"/var/run/docker.sock:/var/run/docker.sock",
			},
			"RestartPolicy": map[string]interface{}{"Name": "unless-stopped"},
			"NetworkMode":   "bridge",
			"Init":          true,
		},
	}
}

func testSpec(t *testing.T) *containerSpec {
	t.Helper()
	spec, err := createSpec(testAttrs())
	if err != nil {
		t.Fatalf("createSpec: %v", err)
	}
	return spec
}

func TestRunSwapOrder(t *testing.T) {
	fd := newFakeDocker(t)
	if err := runSwap(fd.client(), "abc123", "newid", "Alicloud_ECS_CDTPanel"); err != nil {
		t.Fatalf("runSwap: %v", err)
	}
	want := []string{
		"POST /containers/abc123/stop?t=10",
		"DELETE /containers/abc123",
		"POST /containers/newid/rename?name=Alicloud_ECS_CDTPanel",
		"POST /containers/newid/start",
	}
	if got := fd.uris(); !equalStrings(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
}

func TestRunSwapStopsAtFirstError(t *testing.T) {
	cases := []struct {
		name string
		fail string
		want string // expected error substring
		n    int    // calls made before stopping
	}{
		{"stop fails", "POST /containers/abc123/stop", "停止旧容器失败", 1},
		{"remove fails", "DELETE /containers/abc123", "删除旧容器失败", 2},
		{"rename fails", "POST /containers/newid/rename", "改名新容器失败", 3},
		{"start fails", "POST /containers/newid/start", "启动新容器失败", 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fd := newFakeDocker(t)
			fd.fail[c.fail] = http.StatusInternalServerError
			err := runSwap(fd.client(), "abc123", "newid", "Alicloud_ECS_CDTPanel")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want containing %q", err, c.want)
			}
			if got := len(fd.uris()); got != c.n {
				t.Fatalf("calls = %d, want %d (%v)", got, c.n, fd.uris())
			}
		})
	}
}

func TestSwapHelperBody(t *testing.T) {
	body := swapHelperBody(testSpec(t), "newid", "/data")
	if body["Image"] != ImageRepo+":"+ImageTag {
		t.Fatalf("Image = %v", body["Image"])
	}
	cmd, _ := body["Cmd"].([]string)
	if !equalStrings(cmd, []string{"/app/cdt-server", "swap", "abc123", "newid", "Alicloud_ECS_CDTPanel"}) {
		t.Fatalf("Cmd = %v", cmd)
	}
	if _, ok := body["Entrypoint"]; ok {
		t.Fatalf("helper must not override Entrypoint (entrypoint.sh passes args through)")
	}
	env, _ := body["Env"].([]string)
	if !contains(env, "CDT_DATA_DIR=/data") {
		t.Fatalf("Env missing CDT_DATA_DIR: %v", env)
	}
	for _, e := range env {
		if strings.HasPrefix(e, "CDT_VERSION=") || strings.HasPrefix(e, "CDT_COMMIT_SHA=") {
			t.Fatalf("version env leaked into helper: %v", env)
		}
	}
	hostCfg, _ := body["HostConfig"].(map[string]interface{})
	if hostCfg == nil {
		t.Fatalf("no HostConfig")
	}
	if hostCfg["AutoRemove"] != true {
		t.Fatalf("AutoRemove = %v", hostCfg["AutoRemove"])
	}
	if hostCfg["NetworkMode"] != "none" {
		t.Fatalf("NetworkMode = %v", hostCfg["NetworkMode"])
	}
	if rp, _ := hostCfg["RestartPolicy"].(map[string]interface{}); rp["Name"] != "no" {
		t.Fatalf("RestartPolicy = %v", rp)
	}
	binds, _ := hostCfg["Binds"].([]string)
	if !contains(binds, "/opt/data:/data:rw") || !contains(binds, "/var/run/docker.sock:/var/run/docker.sock") {
		t.Fatalf("Binds = %v", binds)
	}
	if n := countPrefix(binds, "/var/run/docker.sock:"); n != 1 {
		t.Fatalf("socket bind appears %d times: %v", n, binds)
	}
	if _, ok := hostCfg["PortBindings"]; ok {
		t.Fatalf("helper must not publish ports")
	}
	if _, ok := body["ExposedPorts"]; ok {
		t.Fatalf("helper must not expose ports")
	}
}

func TestSwapHelperBodyAddsMissingBinds(t *testing.T) {
	attrs := testAttrs()
	host := attrs["HostConfig"].(map[string]interface{})
	// No socket bind, no CDT_DATA_DIR: the helper must add both.
	host["Binds"] = []interface{}{"/opt/data:/data:rw"}
	cfg := attrs["Config"].(map[string]interface{})
	cfg["Env"] = []interface{}{"TZ=Asia/Shanghai"}
	spec, err := createSpec(attrs)
	if err != nil {
		t.Fatalf("createSpec: %v", err)
	}
	body := swapHelperBody(spec, "newid", "/data")
	hostCfg, _ := body["HostConfig"].(map[string]interface{})
	binds, _ := hostCfg["Binds"].([]string)
	if !contains(binds, "/var/run/docker.sock:/var/run/docker.sock") {
		t.Fatalf("socket bind not added: %v", binds)
	}
	env, _ := body["Env"].([]string)
	if !contains(env, "CDT_DATA_DIR=/data") {
		t.Fatalf("CDT_DATA_DIR not injected: %v", env)
	}
}

func TestCreateSwapHelper(t *testing.T) {
	fd := newFakeDocker(t)
	id, err := createSwapHelper(fd.client(), testSpec(t), "newid", "/data")
	if err != nil {
		t.Fatalf("createSwapHelper: %v", err)
	}
	if id != "helperid" {
		t.Fatalf("helper id = %q", id)
	}
	want := []string{
		"DELETE /containers/Alicloud_ECS_CDTPanel-swap",
		"POST /containers/create?name=Alicloud_ECS_CDTPanel-swap",
		"POST /containers/helperid/start",
	}
	if got := fd.uris(); !equalStrings(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	bodies := fd.createBodies()
	if len(bodies) != 1 {
		t.Fatalf("create bodies = %d", len(bodies))
	}
	cmd, _ := bodies[0]["Cmd"].([]interface{})
	if len(cmd) != 5 || cmd[1] != "swap" || cmd[2] != "abc123" || cmd[3] != "newid" || cmd[4] != "Alicloud_ECS_CDTPanel" {
		t.Fatalf("helper Cmd = %v", cmd)
	}
}

func TestRunUpdateUsesHelper(t *testing.T) {
	fd := newFakeDocker(t)
	fd.withFakeSocket(t)
	u := NewWithDataDir("v3.1.5", "7c173892", t.TempDir())
	if err := u.runUpdate(); err != nil {
		t.Fatalf("runUpdate: %v", err)
	}
	want := []string{
		"POST /images/create?fromImage=ghcr.io%2Fgugetang%2Falicloud_ecs_cdtpanel&tag=latest",
		"GET /containers/" + hostnameForTest(t) + "/json",
		"DELETE /containers/Alicloud_ECS_CDTPanel-updating",
		"POST /containers/create?name=Alicloud_ECS_CDTPanel-updating",
		"DELETE /containers/Alicloud_ECS_CDTPanel-swap",
		"POST /containers/create?name=Alicloud_ECS_CDTPanel-swap",
		"POST /containers/helperid/start",
	}
	got := fd.uris()
	if !equalStrings(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	// The old container must never be stopped/removed/renamed/started:
	// stopping it would kill this very process (the v3.1.5 stall).
	for _, uri := range got {
		if strings.Contains(uri, "abc123") {
			t.Fatalf("runUpdate touched the old container: %v", got)
		}
	}
}

func TestDoUpdateWritesProgressFile(t *testing.T) {
	fd := newFakeDocker(t)
	fd.withFakeSocket(t)
	dir := t.TempDir()
	u := NewWithDataDir("v3.1.5", "7c173892", dir)
	u.doUpdate()
	if r := u.LastRun(); r == nil || r.Message != "更新进行中" {
		t.Fatalf("in-memory lastRun = %+v, want in-progress marker", r)
	}
	if u.Running() {
		t.Fatalf("still running after doUpdate returned")
	}
	r, err := LoadLastRunFile(dir)
	if err != nil || r == nil || r.Message != "更新进行中" || r.OK {
		t.Fatalf("persisted lastRun = %+v, err = %v", r, err)
	}
}

func TestDoUpdateFailurePersists(t *testing.T) {
	fd := newFakeDocker(t)
	fd.fail["POST /images/create"] = http.StatusInternalServerError
	fd.withFakeSocket(t)
	dir := t.TempDir()
	u := NewWithDataDir("v3.1.5", "7c173892", dir)
	u.doUpdate()
	r := u.LastRun()
	if r == nil || r.OK || r.Message == "更新进行中" {
		t.Fatalf("in-memory lastRun = %+v, want a failure", r)
	}
	persisted, err := LoadLastRunFile(dir)
	if err != nil || persisted == nil || persisted.Message != r.Message {
		t.Fatalf("persisted lastRun = %+v, err = %v (in-memory %+v)", persisted, err, r)
	}
}

func TestLastRunFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := &RunResult{OK: true, Message: "已更新并重启", At: 1796443297}
	if err := WriteLastRunFile(dir, want); err != nil {
		t.Fatalf("WriteLastRunFile: %v", err)
	}
	got, err := LoadLastRunFile(dir)
	if err != nil {
		t.Fatalf("LoadLastRunFile: %v", err)
	}
	if got == nil || *got != *want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// Missing file is not an error.
	if r, err := LoadLastRunFile(filepath.Join(dir, "nope")); r != nil || err != nil {
		t.Fatalf("missing file: r=%+v err=%v", r, err)
	}
	// Corrupt file is an error.
	if err := os.WriteFile(filepath.Join(dir, LastUpdateFileName), []byte("{nope"), 0644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := LoadLastRunFile(dir); err == nil {
		t.Fatalf("corrupt file: want error, got nil")
	}
	// Missing dir: write fails, load is not an error.
	if err := WriteLastRunFile(filepath.Join(dir, "nope"), want); err == nil {
		t.Fatalf("write to missing dir: want error, got nil")
	}
}

func TestUpdaterLoadLastRun(t *testing.T) {
	dir := t.TempDir()
	want := &RunResult{OK: true, Message: "已更新并重启", At: 1796443297}
	if err := WriteLastRunFile(dir, want); err != nil {
		t.Fatalf("WriteLastRunFile: %v", err)
	}
	u := NewWithDataDir("v3.1.6", "deadbeef", dir)
	u.LoadLastRun()
	if got := u.LastRun(); got == nil || *got != *want {
		t.Fatalf("LastRun = %+v, want %+v", got, want)
	}
	// Corrupt file is ignored silently.
	if err := os.WriteFile(filepath.Join(dir, LastUpdateFileName), []byte("{nope"), 0644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	u2 := NewWithDataDir("v3.1.6", "deadbeef", dir)
	u2.LoadLastRun()
	if got := u2.LastRun(); got != nil {
		t.Fatalf("corrupt file: LastRun = %+v, want nil", got)
	}
	// No file, no data dir: nothing to load.
	u3 := New("v3.1.6", "deadbeef")
	u3.LoadLastRun()
	if got := u3.LastRun(); got != nil {
		t.Fatalf("no data dir: LastRun = %+v, want nil", got)
	}
}

func TestRefreshLastRun(t *testing.T) {
	dir := t.TempDir()
	u := NewWithDataDir("v3.1.6", "deadbeef", dir)
	// Stale in-progress marker + success on disk -> refreshed.
	u.setLast(&RunResult{OK: false, Message: "更新进行中", At: 1})
	if err := WriteLastRunFile(dir, &RunResult{OK: true, Message: "已更新并重启", At: 2}); err != nil {
		t.Fatalf("WriteLastRunFile: %v", err)
	}
	u.refreshLastRun()
	if got := u.LastRun(); got == nil || !got.OK || got.Message != "已更新并重启" {
		t.Fatalf("after refresh LastRun = %+v", got)
	}
	// A real failure marker is never overwritten by a refresh.
	u.setLast(&RunResult{OK: false, Message: "拉取镜像失败", At: 3})
	u.refreshLastRun()
	if got := u.LastRun(); got == nil || got.Message != "拉取镜像失败" {
		t.Fatalf("failure marker must not refresh: %+v", got)
	}
	// In-progress marker with no file on disk stays as-is.
	u.setLast(&RunResult{OK: false, Message: "更新进行中", At: 4})
	if err := os.Remove(filepath.Join(dir, LastUpdateFileName)); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	u.refreshLastRun()
	if got := u.LastRun(); got == nil || got.Message != "更新进行中" {
		t.Fatalf("no file: LastRun = %+v", got)
	}
}

func hostnameForTest(t *testing.T) string {
	t.Helper()
	h, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname: %v", err)
	}
	return h
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func countPrefix(list []string, prefix string) int {
	n := 0
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}
