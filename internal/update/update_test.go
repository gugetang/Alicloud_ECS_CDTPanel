package update

import "testing"

func TestParseVersion(t *testing.T) {
	cases := []struct {
		tag string
		ok  bool
		v   [3]int
	}{
		{"v1.2.3", true, [3]int{1, 2, 3}},
		{"1.2.3", true, [3]int{1, 2, 3}},
		{"v2.9.2-3-g81e69c7", true, [3]int{2, 9, 2}},
		{"V0.1.0", true, [3]int{0, 1, 0}},
		{"dev", false, [3]int{}},
		{"", false, [3]int{}},
		{"v1.2", false, [3]int{}},
		{"v1.2.x", false, [3]int{}},
		{"v1.2.3.4", false, [3]int{}},
		{"v1.-2.3", false, [3]int{}},
	}
	for _, c := range cases {
		v, ok := parseVersion(c.tag)
		if ok != c.ok || (ok && v != c.v) {
			t.Errorf("parseVersion(%q) = %v, %v; want %v, %v", c.tag, v, ok, c.v, c.ok)
		}
	}
}

func TestIsNewerRelease(t *testing.T) {
	cases := []struct {
		name   string
		tag    string
		sha    string
		curVer string
		curSHA string
		want   bool
	}{
		{"newer version", "v2.9.3", "aaa", "v2.9.2", "bbb", true},
		{"same version", "v2.9.2", "aaa", "v2.9.2", "aaa", false},
		{"older release than current", "v2.9.1", "aaa", "v2.9.2", "bbb", false},
		{"main ahead of release is not an update", "v2.9.2", "aaa", "v2.9.3-1-gxxx", "bbb", false},
		{"dev current never reports update", "v9.9.9", "aaa", "dev", "dev", false},
		{"no release", "", "", "v2.9.2", "bbb", false},
		{"unparsable tag falls back to SHA diff", "nightly", "aaa", "dev", "bbb", true},
		{"unparsable tag same SHA", "nightly", "aaa", "dev", "aaa", false},
		{"empty current commit", "v2.9.3", "aaa", "v2.9.2", "", false},
	}
	for _, c := range cases {
		if got := isNewerRelease(c.tag, c.sha, c.curVer, c.curSHA); got != c.want {
			t.Errorf("%s: isNewerRelease(%q, %q, %q, %q) = %v, want %v",
				c.name, c.tag, c.sha, c.curVer, c.curSHA, got, c.want)
		}
	}
}

func TestCreateSpecDropsVersionEnv(t *testing.T) {
	attrs := map[string]interface{}{
		"Id":   "abc123",
		"Name": "/Alicloud_ECS_CDTPanel",
		"Config": map[string]interface{}{
			"Env": []interface{}{
				"TZ=Asia/Shanghai",
				"CDT_VERSION=v2.9.2",
				"CDT_COMMIT_SHA=81e69c73",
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
			"Binds":         []interface{}{"/opt/data:/data:rw"},
			"RestartPolicy": map[string]interface{}{"Name": "unless-stopped"},
			"NetworkMode":   "bridge",
			"Init":          true,
		},
	}
	spec, err := createSpec(attrs)
	if err != nil {
		t.Fatalf("createSpec: %v", err)
	}
	for _, e := range spec.env {
		if e == "CDT_VERSION=v2.9.2" || e == "CDT_COMMIT_SHA=81e69c73" {
			t.Fatalf("version env leaked into rebuild spec: %v", spec.env)
		}
	}
	if spec.name != "Alicloud_ECS_CDTPanel" || spec.restartName != "unless-stopped" {
		t.Fatalf("spec = %+v", spec)
	}
	body := spec.createBody()
	if body["Image"] != ImageRepo+":"+ImageTag {
		t.Fatalf("Image = %v", body["Image"])
	}
}
