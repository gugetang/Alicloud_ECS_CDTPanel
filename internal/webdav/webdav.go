// Package webdav mirrors Python app/webdav.py: cloud backup to a
// WebDAV server (PUT upload, GET download, PROPFIND existence/size/
// modification time, HTTP Basic Auth).
//
// The config lives in the settings table (webdav_url /
// webdav_backup_dir / webdav_username / webdav_password /
// webdav_enabled). The backup file itself holds all credentials
// (including the master key), so it must only go to a WebDAV server
// the user trusts.
//
// Address and directory: webdav_url is the server address, the
// backup directory is appended with the fixed file name
// cdt-backup.json. When the directory is empty, webdav_url is used
// as the complete file address (old configuration, kept compatible).
package webdav

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gugetang/Alicloud_ECS_CDTPanel/internal/backup"
)

// Timeout mirrors Python TIMEOUT.
const Timeout = 30 * time.Second

// BackupFilename is the fixed backup file name on the server.
const BackupFilename = "cdt-backup.json"

// Error is a user-facing WebDAV error (its message can be shown
// directly), mirroring Python WebDAVError.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func davErr(format string, args ...interface{}) *Error {
	return &Error{msg: fmt.Sprintf(format, args...)}
}

// Config is the WebDAV configuration read from settings.
type Config struct {
	Enabled   bool
	URL       string
	BackupDir string
	Username  string
	Password  string
}

// GetConfig reads the WebDAV config out of a settings map.
func GetConfig(settings map[string]string) Config {
	return Config{
		Enabled:   settings["webdav_enabled"] == "1",
		URL:       strings.TrimSpace(settings["webdav_url"]),
		BackupDir: strings.TrimSpace(settings["webdav_backup_dir"]),
		Username:  strings.TrimSpace(settings["webdav_username"]),
		Password:  settings["webdav_password"],
	}
}

// FileURL builds the complete address of the backup file.
// Non-empty backup dir: address + dir + file name. Empty dir: the
// address itself is the complete file address (old configuration).
func FileURL(rawurl, backupDir string) string {
	rawurl = strings.TrimSpace(rawurl)
	backupDir = strings.TrimSpace(backupDir)
	if backupDir == "" {
		return rawurl
	}
	base := strings.TrimRight(rawurl, "/")
	d := "/" + strings.Trim(backupDir, "/")
	return base + d + "/" + BackupFilename
}

// Client is a minimal WebDAV client: PROPFIND / PUT / GET.
type Client struct {
	URL        string
	Username   string
	Password   string
	HTTPClient *http.Client
}

// NewClient validates the address (must be http(s)://) and builds a
// client. Basic Auth is only sent when a username is given.
func NewClient(rawurl, username, password string) (*Client, error) {
	if err := checkURL(rawurl); err != nil {
		return nil, err
	}
	return &Client{
		URL:        rawurl,
		Username:   username,
		Password:   password,
		HTTPClient: &http.Client{Timeout: Timeout},
	}, nil
}

func checkURL(rawurl string) error {
	if strings.TrimSpace(rawurl) == "" {
		return davErr("未配置 WebDAV 地址")
	}
	u, err := url.Parse(rawurl)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return davErr("WebDAV 地址必须是 http(s):// 开头的完整地址")
	}
	return nil
}

// ClientFromSettings builds a client from the settings map; an
// unconfigured address reports a readable error.
func ClientFromSettings(settings map[string]string) (*Client, error) {
	cfg := GetConfig(settings)
	u := FileURL(cfg.URL, cfg.BackupDir)
	if strings.TrimSpace(u) == "" {
		return nil, davErr("未配置 WebDAV 地址，请先在备份设置里填写")
	}
	return NewClient(u, cfg.Username, cfg.Password)
}

func (c *Client) request(method string, data []byte) (*http.Response, []byte, error) {
	var body io.Reader
	if data != nil {
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.URL, body)
	if err != nil {
		return nil, nil, err
	}
	if method == "PROPFIND" {
		req.Header.Set("Depth", "0")
	}
	if method == "PUT" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Username != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, nil, davErr("连接 WebDAV 失败：%v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	return resp, b, nil
}

func authError(resp *http.Response) *Error {
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return davErr("WebDAV 认证失败：用户名或密码不对")
	}
	return davErr("WebDAV 返回 HTTP %d", resp.StatusCode)
}

// PropfindResult is the result of Propfind.
type PropfindResult struct {
	Exists   bool   `json:"exists"`
	Size     *int64 `json:"size"`
	Modified string `json:"modified,omitempty"`
}

// Propfind checks whether the cloud backup file exists, and its
// size / modification time. 404 means the server and auth are fine,
// only the file has not been uploaded yet.
func (c *Client) Propfind() (*PropfindResult, error) {
	resp, body, err := c.request("PROPFIND", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return &PropfindResult{Exists: false}, nil
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != 207 {
		return nil, authError(resp)
	}
	size, modified := parsePropfind(body)
	return &PropfindResult{Exists: true, Size: size, Modified: modified}, nil
}

// parsePropfind extracts getcontentlength / getlastmodified from a
// PROPFIND multistatus body, tolerating malformed XML.
func parsePropfind(body []byte) (*int64, string) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	var size *int64
	var modified string
	cur := ""
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			cur = t.Name.Local
		case xml.EndElement:
			cur = ""
		case xml.CharData:
			text := strings.TrimSpace(string(t))
			if text == "" {
				continue
			}
			switch cur {
			case "getcontentlength":
				if n, err := strconv.ParseInt(text, 10, 64); err == nil {
					v := n
					size = &v
				}
			case "getlastmodified":
				modified = text
			}
		}
	}
	return size, modified
}

// Put uploads the backup, returning the byte count.
func (c *Client) Put(data []byte) (int, error) {
	resp, _, err := c.request("PUT", data)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return 0, authError(resp)
	}
	return len(data), nil
}

// Get downloads the backup file contents.
func (c *Client) Get() ([]byte, error) {
	resp, body, err := c.request("GET", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, davErr("云端没有备份文件")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, authError(resp)
	}
	return body, nil
}

// UploadBackup builds the current whole-database backup and uploads
// it, returning its size and export time.
func (c *Client) UploadBackup(bs *backup.Service) (map[string]interface{}, error) {
	data, err := bs.BuildBackup()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	size, err := c.Put(raw)
	if err != nil {
		return nil, err
	}
	exportedAt, _ := data["exported_at"].(string)
	return map[string]interface{}{"size": size, "exported_at": exportedAt}, nil
}

// DownloadBackup downloads the backup from the server and restores
// it wholesale, returning the restored row counts per table.
func (c *Client) DownloadBackup(bs *backup.Service) (map[string]int, error) {
	raw, err := c.Get()
	if err != nil {
		return nil, err
	}
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, davErr("云端备份文件不是合法的 JSON")
	}
	data, ok := v.(map[string]interface{})
	if !ok {
		return nil, davErr("云端备份无效：备份文件不是 JSON 对象")
	}
	counts, err := bs.RestoreBackup(data)
	if err != nil {
		return nil, davErr("云端备份无效：%v", err)
	}
	return counts, nil
}
