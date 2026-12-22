package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	sha       = "0123456789012345678901234567890123456789"
	base      = "/v3/organizations/org-example/code-scans"
	token     = "fixture-secret"
	started   = `{"scan_id":"scan-example"}`
	completed = `{"scan_id":"scan-example","repo_name":"example/test","scan_type":"security","status":"completed"}`
	clean     = `{"items":[],"total":null}`
)

func environment(t *testing.T) {
	t.Setenv("DEVIN_API_KEY", token)
	t.Setenv("DEVIN_ORG_ID", "org-example")
	t.Setenv("GITHUB_REPOSITORY", "example/test")
	t.Setenv("GITHUB_SHA", sha)
}

func TestEnvironment(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"DEVIN_API_KEY", ""}, {"DEVIN_ORG_ID", ""}, {"DEVIN_ORG_ID", "org-../bad"}, {"GITHUB_REPOSITORY", ""}, {"GITHUB_SHA", ""}, {"GITHUB_SHA", "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			environment(t)
			t.Setenv(tc.name, tc.value)
			if _, err := fromEnv(); err == nil {
				t.Error("accepted invalid environment")
			}
		})
	}
}

type reply struct{ target, body string }

func post(body string) reply { return reply{"POST " + base, body} }
func poll(body string) reply { return reply{"GET " + base + "/scan-example", body} }
func findings(body string) reply {
	return reply{"GET " + base + "/findings?first=1&scan_id=scan-example&status=open", body}
}

func TestScan(t *testing.T) {
	start, done, empty := post(started), poll(completed), findings(clean)
	status := func(s string) reply { return poll(strings.Replace(completed, "completed", s, 1)) }
	for _, tc := range []struct {
		name    string
		replies []reply
		wantErr string
	}{
		{"clean", []reply{start, done, empty}, ""},
		{"poll until done", []reply{start, status("waiting"), status("pending"), status("running"), done, findings(`{"items":[]}`)}, ""},
		{"retry reads", []reply{start, poll("503"), done, findings("disconnect"), findings(`{"items":[],"has_next_page":false,"total":0,"end_cursor":null}`)}, ""},
		{"lost start", []reply{post("disconnect")}, "start scan"},
		{"unavailable start", []reply{post("503")}, "HTTP 503"},
		{"redirect", []reply{post("307")}, "HTTP 307"},
		{"malformed start", []reply{post(started + started)}, "invalid scan response"},
		{"invalid id", []reply{post(`{"scan_id":"scan-../other"}`)}, "invalid scan ID"},
		{"echoed token", []reply{post(`{"scan_id":"scan-fixture-secret"}`)}, "invalid scan ID"},
		{"read limit", []reply{start, poll("503"), poll("503"), poll("503"), poll("503")}, "HTTP 503"},
		{"unauthorized", []reply{start, poll("401")}, "HTTP 401"},
		{"malformed poll", []reply{start, poll("[")}, "invalid scan response"},
		{"wrong scan", []reply{start, poll(strings.Replace(completed, "scan-example", "scan-other", 1))}, "identity"},
		{"wrong repo", []reply{start, poll(strings.Replace(completed, "example/test", "example/other", 1))}, "identity"},
		{"wrong type", []reply{start, poll(strings.Replace(completed, "security", "performance", 1))}, "identity"},
		{"wrong commit", []reply{start, poll(`{"commit_sha":"other",` + completed[1:])}, "identity"},
		{"failed", []reply{start, status("failed")}, "scan failed"},
		{"cancelled", []reply{start, status("cancelled")}, "scan cancelled"},
		{"interactive", []reply{start, status("awaiting_user_input")}, "unexpected"},
		{"unknown", []reply{start, status(token)}, "unexpected"},
		{"timeout", []reply{start, status("running")}, "deadline exceeded"},
		{"open", []reply{start, done, findings(`{"items":[{}]}`)}, "zero open"},
		{"total", []reply{start, done, findings(`{"items":[],"total":1}`)}, "zero open"},
		{"more", []reply{start, done, findings(`{"items":[],"has_next_page":true}`)}, "zero open"},
		{"null flag", []reply{start, done, findings(`{"items":[],"has_next_page":null}`)}, "zero open"},
		{"cursor", []reply{start, done, findings(`{"items":[],"end_cursor":"next"}`)}, "zero open"},
		{"missing items", []reply{start, done, findings("{}")}, "zero open"},
		{"null items", []reply{start, done, findings(`{"items":null}`)}, "zero open"},
		{"duplicate", []reply{start, done, findings(`{"items":[{}],"items":[]}`)}, "invalid scan response"},
		{"multiple pages", []reply{start, done, findings(clean + clean)}, "invalid scan response"},
		{"empty body", []reply{start, done, findings("")}, "invalid scan response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			environment(t)
			g, err := fromEnv()
			if err != nil {
				t.Fatal(err)
			}
			if g.api != "https://api.devin.ai"+base {
				t.Fatal("unexpected API URL")
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(tc.replies) || r.Method+" "+r.RequestURI != tc.replies[i].target {
					t.Errorf("unexpected request %d: %s %s", i, r.Method, r.RequestURI)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("wrong authorization")
				}
				if r.Method == http.MethodPost {
					var got map[string]any
					want := map[string]any{"repo_name": "example/test", "commit_sha": sha, "interactive": false, "scan_type": "security"}
					if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
						t.Error("unexpected start payload")
					}
				}
				switch body := tc.replies[i].body; body {
				case "disconnect":
					panic(http.ErrAbortHandler)
				case "503":
					http.Error(w, token, http.StatusServiceUnavailable)
				case "401":
					http.Error(w, token, http.StatusUnauthorized)
				case "307":
					http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
				default:
					io.WriteString(w, body)
				}
			}))
			defer server.Close()
			g.api = server.URL + base
			g.pollInterval, g.backoff = 0, 0
			ctx := t.Context()
			if tc.name == "timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
				g.pollInterval = time.Minute
			}
			var out bytes.Buffer
			err = g.run(ctx, &out)
			if strings.Contains(fmt.Sprint(err)+out.String(), token) {
				t.Fatal("credential leaked")
			}
			if got := int(calls.Load()); got != len(tc.replies) {
				t.Errorf("got %d calls, want %d", got, len(tc.replies))
			}
			if tc.wantErr == "" {
				if err != nil || !strings.Contains(out.String(), "https://app.devin.ai/code-scan/example") || !strings.Contains(out.String(), "zero open findings for "+sha) {
					t.Fatalf("output %q, error %v", out.String(), err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(out.String(), "Scan completed") {
				t.Fatalf("want failure containing %q, got %v, output %q", tc.wantErr, err, out.String())
			}
		})
	}
}
