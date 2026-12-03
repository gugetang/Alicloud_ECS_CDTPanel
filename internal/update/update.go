// Package update mirrors Python app/update.py: check GitHub for the
// latest published release, and self-update by pulling the :latest
// image and recreating the container through the Docker Engine API
// on the unix socket (/var/run/docker.sock, stdlib http only).
//
// Update decisions only consider published releases: a newer commit
// on main without a release is not an update, because :latest is
// only pushed when a v* tag is built.
package update

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Repo is the GitHub repository checked for releases.
	Repo = "gugetang/Alicloud_ECS_CDTPanel"
	// ImageRepo is the image pulled for an update.
	ImageRepo = "ghcr.io/gugetang/alicloud_ecs_cdtpanel"
	// ImageTag is the tag pulled for an update.
	ImageTag = "latest"
	// ReleasesAPI returns the latest published release (GitHub
	// excludes drafts and prereleases here).
	ReleasesAPI = "https://api.github.com/repos/" + Repo + "/releases/latest"
	// CommitsAPI resolves a tag to its commit SHA.
	CommitsAPI = "https://api.github.com/repos/" + Repo + "/commits"
	// ManualCmd is the fallback instruction when no Docker socket
	// is available.
	ManualCmd = "docker compose pull && docker compose up -d"
	// DockerSocket is the Docker Engine socket.
	DockerSocket = "/var/run/docker.sock"
)

// cacheTTL mirrors Python _CACHE_TTL: unauthenticated GitHub calls
// are limited to 60/hour, so results are cached for 1 hour.
const cacheTTL = time.Hour

// ReleaseInfo is the latest published release.
type ReleaseInfo struct {
	Tag     string `json:"tag"`
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Date    string `json:"date"`
}

// RunResult is the outcome of the last update run.
type RunResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	At      int64  `json:"at"`
}

// Status is the update status payload (mirrors Python status()).
type Status struct {
	CurrentVersion  string     `json:"current_version"`
	LatestVersion   string     `json:"latest_version"`
	LatestMessage   string     `json:"latest_message"`
	LatestDate      string     `json:"latest_date"`
	UpdateAvailable bool       `json:"update_available"`
	CheckedAt       int64      `json:"checked_at"`
	OK              bool       `json:"ok"`
	Error           string     `json:"error,omitempty"`
	Running         bool       `json:"running"`
	LastRun         *RunResult `json:"last_run"`
}

// StartResult is the outcome of StartUpdate.
type StartResult struct {
	Started bool   `json:"started"`
	Message string `json:"message"`
	Manual  string `json:"manual,omitempty"`
}

// Updater holds the current version/commit (injected at build time
// via CDT_VERSION / CDT_COMMIT_SHA), a 1-hour release cache and the
// in-memory update run state (_run_state in Python).
type Updater struct {
	Version    string
	CommitSHA  string
	HTTPClient *http.Client

	mu       sync.Mutex
	cacheAt  time.Time
	hasCache bool
	cacheOK  bool
	cacheRel *ReleaseInfo
	cacheErr string

	runMu   sync.Mutex
	running bool
	lastRun *RunResult
}

// New creates an Updater for the given current version and commit
// ("dev" when not injected).
func New(version, commit string) *Updater {
	return &Updater{
		Version:    version,
		CommitSHA:  commit,
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// Status returns the update status, using the 1-hour cache.
func (u *Updater) Status() Status {
	ok, rel, errMsg := u.checkLatest(false)
	st := Status{CurrentVersion: u.Version, OK: ok, Error: errMsg}
	if rel != nil {
		st.LatestVersion = rel.Tag
		if st.LatestVersion == "" && len(rel.SHA) >= 7 {
			st.LatestVersion = rel.SHA[:7]
		}
		st.LatestMessage = rel.Message
		st.LatestDate = rel.Date
		st.UpdateAvailable = isNewerRelease(rel.Tag, rel.SHA, u.Version, u.CommitSHA)
	}
	u.mu.Lock()
	st.CheckedAt = u.cacheAt.Unix()
	u.mu.Unlock()
	u.runMu.Lock()
	st.Running = u.running
	st.LastRun = u.lastRun
	u.runMu.Unlock()
	return st
}

// Check forces a refresh of the release cache, then returns Status.
func (u *Updater) Check() Status {
	u.checkLatest(true)
	return u.Status()
}

// StartUpdate starts a background update. It returns started:false
// when an update is already running, or when no Docker socket is
// available (with the manual command instead).
func (u *Updater) StartUpdate() StartResult {
	u.runMu.Lock()
	if u.running {
		u.runMu.Unlock()
		return StartResult{Started: false, Message: "更新已在进行中"}
	}
	u.runMu.Unlock()
	if _, err := os.Stat(DockerSocket); err != nil {
		return StartResult{
			Started: false,
			Message: "未检测到 Docker socket，无法在线更新",
			Manual:  ManualCmd,
		}
	}
	go u.doUpdate()
	return StartResult{Started: true, Message: "更新已开始，容器将重启"}
}

// Running reports whether an update is in progress.
func (u *Updater) Running() bool {
	u.runMu.Lock()
	defer u.runMu.Unlock()
	return u.running
}

// LastRun returns the outcome of the last update run, if any.
func (u *Updater) LastRun() *RunResult {
	u.runMu.Lock()
	defer u.runMu.Unlock()
	return u.lastRun
}

func (u *Updater) setRunning(v bool) {
	u.runMu.Lock()
	u.running = v
	u.runMu.Unlock()
}

func (u *Updater) setLast(r *RunResult) {
	u.runMu.Lock()
	u.lastRun = r
	u.runMu.Unlock()
}

// checkLatest fetches the latest release, honouring the 1-hour
// cache unless force is set. Returns (ok, release, error message).
func (u *Updater) checkLatest(force bool) (bool, *ReleaseInfo, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !force && u.hasCache && time.Since(u.cacheAt) < cacheTTL {
		return u.cacheOK, u.cacheRel, u.cacheErr
	}
	rel, err := u.fetchLatest()
	u.cacheAt = time.Now()
	u.hasCache = true
	if err != nil {
		u.cacheOK = false
		u.cacheRel = nil
		u.cacheErr = err.Error()
		return false, nil, u.cacheErr
	}
	u.cacheOK = true
	u.cacheRel = rel
	u.cacheErr = ""
	return true, rel, ""
}

// fetchLatest returns the latest published release. No release yet
// (releases/latest 404) yields an empty ReleaseInfo, not an error.
func (u *Updater) fetchLatest() (*ReleaseInfo, error) {
	rel, status, err := u.getJSON(ReleasesAPI)
	if err != nil {
		if status == http.StatusNotFound {
			return &ReleaseInfo{}, nil
		}
		return nil, err
	}
	tag := strings.TrimSpace(strVal(rel["tag_name"]))
	if tag == "" {
		return &ReleaseInfo{}, nil
	}
	commit, _, err := u.getJSON(CommitsAPI + "/" + url.PathEscape(tag))
	if err != nil {
		return nil, err
	}
	body := strings.TrimSpace(strVal(rel["body"]))
	message := body
	if message != "" {
		message = strings.SplitN(message, "\n", 2)[0]
	} else {
		message = strVal(rel["name"])
	}
	date := strVal(rel["published_at"])
	if date == "" {
		if c, ok := commit["commit"].(map[string]interface{}); ok {
			if cm, ok := c["committer"].(map[string]interface{}); ok {
				date = strVal(cm["date"])
			}
		}
	}
	return &ReleaseInfo{Tag: tag, SHA: strVal(commit["sha"]), Message: message, Date: date}, nil
}

// getJSON GETs a JSON object from the GitHub API, returning the
// decoded body, the HTTP status and an error for non-2xx responses.
func (u *Updater) getJSON(rawurl string) (map[string]interface{}, int, error) {
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Alicloud-ECS-CDTPanel")
	resp, err := u.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("GitHub API 返回 HTTP %d", resp.StatusCode)
	}
	var out map[string]interface{}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, resp.StatusCode, err
	}
	if out == nil {
		out = map[string]interface{}{}
	}
	return out, resp.StatusCode, nil
}

func strVal(v interface{}) string {
	s, _ := v.(string)
	return s
}

// parseVersion parses vX.Y.Z (or X.Y.Z) into [X Y Z]; a git describe
// suffix (vX.Y.Z-N-gSHA) is stripped to the baseline version.
// Returns false when the tag is not a plain X.Y.Z version.
func parseVersion(tag string) ([3]int, bool) {
	var out [3]int
	if tag == "" {
		return out, false
	}
	s := strings.TrimSpace(tag)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if i := strings.Index(s, "-"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" {
			return out, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return out, false
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// isNewerRelease reports whether the latest published release is
// newer than the current build. "dev" (no injected commit) cannot
// be compared, so it never reports an update. When both tags parse
// as versions, compare versions (main ahead of the release is not
// an update); otherwise fall back to comparing SHAs.
func isNewerRelease(latestTag, latestSHA, currentVersion, currentCommit string) bool {
	if latestTag == "" && latestSHA == "" {
		return false // no published release yet
	}
	if currentCommit == "" || currentCommit == "dev" {
		return false
	}
	relVer, relOK := parseVersion(latestTag)
	curVer, curOK := parseVersion(currentVersion)
	if relOK && curOK {
		for i := 0; i < 3; i++ {
			if relVer[i] != curVer[i] {
				return relVer[i] > curVer[i]
			}
		}
		return false
	}
	return latestSHA != "" && latestSHA != currentCommit
}

// ---------------- self-update via the Docker socket ----------------

// doUpdate runs in the background: pull the image, recreate the
// container from the old one's inspect config, start it. The panel
// process exits with the old container; callers only get "started".
func (u *Updater) doUpdate() {
	u.setRunning(true)
	u.setLast(&RunResult{OK: false, Message: "更新进行中", At: time.Now().Unix()})
	err := u.runUpdate()
	if err != nil {
		u.setLast(&RunResult{OK: false, Message: err.Error(), At: time.Now().Unix()})
	} else {
		u.setLast(&RunResult{OK: true, Message: "已更新并重启", At: time.Now().Unix()})
	}
	u.setRunning(false)
}

func (u *Updater) runUpdate() error {
	cli := newDockerClient()
	if err := cli.pullImage(); err != nil {
		return err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	attrs, err := cli.inspectContainer(hostname)
	if err != nil {
		// Fall back to the compose container name.
		attrs, err = cli.inspectContainer("Alicloud_ECS_CDTPanel")
		if err != nil {
			return err
		}
	}
	spec, err := createSpec(attrs)
	if err != nil {
		return err
	}
	tmpName := spec.name + "-updating"
	// Create the new container (not started) first: if creation
	// fails, the old container is untouched.
	newID, err := cli.createContainer(tmpName, spec)
	if err != nil {
		return err
	}
	_ = cli.stopContainer(spec.id, 10)
	_ = cli.removeContainer(spec.id)
	if err := cli.renameContainer(newID, spec.name); err != nil {
		return err
	}
	return cli.startContainer(newID)
}

// containerSpec is the rebuild config derived from the old
// container's inspect output.
type containerSpec struct {
	id           string
	name         string
	env          []string
	cmd          []string
	entrypoint   []string
	portBindings map[string]interface{}
	binds        []string
	restartName  string
	networkMode  string
	init         bool
}

// createSpec builds the rebuild spec from inspect output, carrying
// environment, command, entrypoint, ports, volumes, restart policy
// and network over verbatim — except CDT_VERSION / CDT_COMMIT_SHA,
// which are image-injected version markers: carrying them over
// would pin the new container to the old version forever.
func createSpec(attrs map[string]interface{}) (*containerSpec, error) {
	cfg, _ := attrs["Config"].(map[string]interface{})
	host, _ := attrs["HostConfig"].(map[string]interface{})
	name := strings.TrimPrefix(strVal(attrs["Name"]), "/")
	if name == "" {
		return nil, fmt.Errorf("当前容器没有名称，无法重建")
	}
	spec := &containerSpec{
		id:          strVal(attrs["Id"]),
		name:        name,
		restartName: "unless-stopped",
	}
	for _, e := range toStringSlice(cfg["Env"]) {
		if strings.HasPrefix(e, "CDT_VERSION=") || strings.HasPrefix(e, "CDT_COMMIT_SHA=") {
			continue
		}
		spec.env = append(spec.env, e)
	}
	spec.cmd = toStringSlice(cfg["Cmd"])
	spec.entrypoint = toStringSlice(cfg["Entrypoint"])
	if pb, ok := host["PortBindings"].(map[string]interface{}); ok {
		spec.portBindings = pb
	}
	spec.binds = toStringSlice(host["Binds"])
	if rp, ok := host["RestartPolicy"].(map[string]interface{}); ok {
		if n := strVal(rp["Name"]); n != "" {
			spec.restartName = n
		}
	}
	spec.networkMode = strVal(host["NetworkMode"])
	if init, ok := host["Init"].(bool); ok {
		spec.init = init
	}
	return spec, nil
}

// createBody renders the Docker create-container request body.
func (s *containerSpec) createBody() map[string]interface{} {
	cfg := map[string]interface{}{
		"Image": ImageRepo + ":" + ImageTag,
	}
	if len(s.env) > 0 {
		cfg["Env"] = s.env
	}
	if len(s.cmd) > 0 {
		cfg["Cmd"] = s.cmd
	}
	if len(s.entrypoint) > 0 {
		cfg["Entrypoint"] = s.entrypoint
	}
	if len(s.portBindings) > 0 {
		exposed := map[string]interface{}{}
		for port := range s.portBindings {
			exposed[port] = struct{}{}
		}
		cfg["ExposedPorts"] = exposed
	}
	if len(s.binds) > 0 {
		vols := map[string]interface{}{}
		for _, b := range s.binds {
			parts := strings.Split(b, ":")
			if len(parts) >= 2 && parts[1] != "" {
				vols[parts[1]] = struct{}{}
			}
		}
		if len(vols) > 0 {
			cfg["Volumes"] = vols
		}
	}
	hostCfg := map[string]interface{}{
		"RestartPolicy": map[string]interface{}{"Name": s.restartName},
	}
	if len(s.portBindings) > 0 {
		hostCfg["PortBindings"] = s.portBindings
	}
	if len(s.binds) > 0 {
		hostCfg["Binds"] = s.binds
	}
	if s.networkMode != "" {
		hostCfg["NetworkMode"] = s.networkMode
	}
	if s.init {
		hostCfg["Init"] = true
	}
	body := map[string]interface{}{
		"HostConfig": hostCfg,
	}
	for k, v := range cfg {
		body[k] = v
	}
	// Named networks: attach the new container to the same network.
	// (host/none/bridge/default need no explicit endpoint config.)
	switch s.networkMode {
	case "", "host", "none", "bridge", "default":
	default:
		body["NetworkingConfig"] = map[string]interface{}{
			"EndpointsConfig": map[string]interface{}{
				s.networkMode: map[string]interface{}{},
			},
		}
	}
	return body
}

func toStringSlice(v interface{}) []string {
	list, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// dockerClient is a minimal Docker Engine API client over the unix
// socket, using only the standard library.
type dockerClient struct {
	http *http.Client
}

func newDockerClient() *dockerClient {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", DockerSocket)
		},
	}
	return &dockerClient{http: &http.Client{Transport: tr}}
}

func (d *dockerClient) do(method, path string, body interface{}) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://localhost"+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(data))
		if msg == "" {
			msg = resp.Status
		}
		return resp.StatusCode, data, fmt.Errorf("Docker API %s %s 返回 HTTP %d：%s", method, path, resp.StatusCode, msg)
	}
	return resp.StatusCode, data, nil
}

// pullImage pulls :latest; the progress stream is consumed fully
// and any embedded error object fails the pull.
func (d *dockerClient) pullImage() error {
	_, data, err := d.do(http.MethodPost,
		"/images/create?fromImage="+url.QueryEscape(ImageRepo)+"&tag="+ImageTag, nil)
	if err != nil {
		return err
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var obj map[string]interface{}
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		if msg, ok := obj["error"].(string); ok && msg != "" {
			return fmt.Errorf("拉取镜像失败：%s", msg)
		}
	}
	return nil
}

func (d *dockerClient) inspectContainer(name string) (map[string]interface{}, error) {
	_, data, err := d.do(http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil)
	if err != nil {
		return nil, err
	}
	var attrs map[string]interface{}
	if err := json.Unmarshal(data, &attrs); err != nil {
		return nil, err
	}
	return attrs, nil
}

func (d *dockerClient) createContainer(name string, spec *containerSpec) (string, error) {
	_, data, err := d.do(http.MethodPost,
		"/containers/create?name="+url.QueryEscape(name), spec.createBody())
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", fmt.Errorf("创建容器失败：未返回容器 ID")
	}
	return out.ID, nil
}

func (d *dockerClient) stopContainer(id string, timeout int) error {
	_, _, err := d.do(http.MethodPost,
		"/containers/"+url.PathEscape(id)+"/stop?t="+strconv.Itoa(timeout), nil)
	return err
}

func (d *dockerClient) removeContainer(id string) error {
	_, _, err := d.do(http.MethodDelete, "/containers/"+url.PathEscape(id), nil)
	return err
}

func (d *dockerClient) renameContainer(id, name string) error {
	_, _, err := d.do(http.MethodPost,
		"/containers/"+url.PathEscape(id)+"/rename?name="+url.QueryEscape(name), nil)
	return err
}

func (d *dockerClient) startContainer(id string) error {
	_, _, err := d.do(http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil)
	return err
}
