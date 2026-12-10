package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const testAdminToken = "test-admin-token-0123456789abcdef"

func (a *api) adminLogin(token string) (*http.Response, string) {
	a.t.Helper()
	body, _ := json.Marshal(map[string]string{"token": token})
	resp, _ := a.do(http.MethodPost, "/admin/login", "", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	for _, c := range resp.Cookies() {
		if c.Name == "aura_admin" {
			return resp, c.Name + "=" + c.Value
		}
	}
	return resp, ""
}

func TestAdminDashboard(t *testing.T) {
	a := newAPI(t, 1<<20)

	if resp, _ := a.do(http.MethodGet, "/admin/api/overview", "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no cookie: %d", resp.StatusCode)
	}
	if resp, cookie := a.adminLogin("wrong"); resp.StatusCode != http.StatusUnauthorized || cookie != "" {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	// A clinic's session token opens nothing here.
	doctor, _ := a.login("admin", testPassword)
	if resp, _ := a.do(http.MethodGet, "/admin/api/overview", doctor, nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("doctor's token: %d", resp.StatusCode)
	}
	if resp, _ := a.do(http.MethodGet, "/admin/api/overview", "", nil, map[string]string{"Cookie": "aura_admin=9999999999.deadbeef"}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged cookie: %d", resp.StatusCode)
	}

	// The doctor's app says who it is; the dashboard shows it.
	if resp, _ := a.do(http.MethodPost, "/v1/ping", doctor, nil, map[string]string{"X-Aura-Version": "1.9.0", "X-Aura-Platform": "windows"}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("ping: %d", resp.StatusCode)
	}
	a.startUpload(doctor)

	resp, cookie := a.adminLogin(testAdminToken)
	if resp.StatusCode != http.StatusNoContent || cookie == "" {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	resp, data := a.do(http.MethodGet, "/admin/api/overview", "", nil, map[string]string{"Cookie": cookie})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overview: %d %s", resp.StatusCode, data)
	}
	var out struct {
		Summary struct {
			Uploading   int `json:"uploading"`
			OnlineUsers int `json:"online_users"`
		} `json:"summary"`
		Users []struct {
			AppVersion string `json:"app_version"`
			Platform   string `json:"platform"`
			Online     bool   `json:"online"`
		} `json:"users"`
		Clinics      []map[string]any `json:"clinics"`
		Appointments []map[string]any `json:"appointments"`
		Days         []map[string]any `json:"days"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Summary.Uploading != 1 || out.Summary.OnlineUsers != 1 || len(out.Clinics) != 1 || len(out.Appointments) != 1 || len(out.Days) != 30 {
		t.Fatalf("overview: %s", data)
	}
	if len(out.Users) != 1 || out.Users[0].AppVersion != "1.9.0" || out.Users[0].Platform != "windows" || !out.Users[0].Online {
		t.Fatalf("users: %+v", out.Users)
	}
	// Metadata only: the transcript and the card never reach the dashboard.
	if strings.Contains(string(data), "transcript") || strings.Contains(string(data), `"card"`) {
		t.Fatalf("content leaked: %s", data)
	}

	resp, page := a.do(http.MethodGet, "/admin/", "", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "app.js") ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("page: %d %s", resp.StatusCode, page)
	}
	if resp, _ := a.do(http.MethodGet, "/admin", "", nil, nil); resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("/admin: %d", resp.StatusCode)
	}
}

func TestAdminLoginIsLimited(t *testing.T) {
	a := newAPI(t, 1<<20)
	for range 10 {
		a.adminLogin("wrong")
	}
	if resp, _ := a.adminLogin(testAdminToken); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("after 10 wrong tokens: %d", resp.StatusCode)
	}
}
