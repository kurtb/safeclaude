// Command release-scan gates publication of GITHUB_SHA on a clean security scan.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	orgID     = regexp.MustCompile(`^org-[a-zA-Z0-9-]+$`)
	commitSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)
	scanID    = regexp.MustCompile(`^scan-[a-zA-Z0-9-]+$`)
)

type gate struct {
	api, token, repo, sha string
	client                *http.Client
	pollInterval, backoff time.Duration
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 175*time.Minute)
	g, err := fromEnv()
	if err == nil {
		err = g.run(ctx, os.Stdout)
		if err != nil && ctx.Err() != nil {
			err = errors.New("timed out after 175 minutes waiting for the scan")
		}
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Release stopped:", err)
		os.Exit(1)
	}
}

func fromEnv() (*gate, error) {
	org := os.Getenv("DEVIN_ORG_ID")
	g := &gate{token: os.Getenv("DEVIN_API_KEY"), repo: os.Getenv("GITHUB_REPOSITORY"), sha: os.Getenv("GITHUB_SHA"),
		pollInterval: 30 * time.Second, backoff: time.Second}
	switch {
	case g.token == "":
		return nil, errors.New("missing DEVIN_API_KEY")
	case !orgID.MatchString(org):
		return nil, errors.New("missing or invalid DEVIN_ORG_ID")
	case g.repo == "":
		return nil, errors.New("missing GITHUB_REPOSITORY")
	case !commitSHA.MatchString(g.sha):
		return nil, errors.New("missing or invalid GITHUB_SHA")
	}
	g.api = "https://api.devin.ai/v3/organizations/" + org + "/code-scans"
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default HTTP transport was replaced")
	}
	transport := base.Clone()
	transport.DialContext = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	g.client = &http.Client{Transport: transport, Timeout: time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return g, nil
}

func (g *gate) run(ctx context.Context, out io.Writer) error {
	payload, err := json.Marshal(map[string]any{"repo_name": g.repo, "commit_sha": g.sha, "scan_type": "security", "interactive": false})
	if err != nil {
		return fmt.Errorf("encode scan request: %w", err)
	}
	start, _, err := g.request(ctx, http.MethodPost, "", payload)
	if err != nil {
		return fmt.Errorf("start scan: %w", err)
	}
	id, _ := start["scan_id"].(string)
	if !scanID.MatchString(id) || strings.Contains(id, g.token) {
		return errors.New("invalid scan ID")
	}
	fmt.Fprintf(out, "Devin Security scan for %s: https://app.devin.ai/code-scan/%s\n", g.sha, strings.TrimPrefix(id, "scan-"))
	for {
		record, err := g.read(ctx, "/"+id)
		if err != nil {
			return fmt.Errorf("poll scan: %w", err)
		}
		// The POST pins the commit. Polls may omit it but must never contradict it.
		sha, hasSHA := record["commit_sha"]
		if record["scan_id"] != id || record["repo_name"] != g.repo || record["scan_type"] != "security" || (hasSHA && sha != g.sha) {
			return errors.New("could not verify scan identity; see the scan link above")
		}
		status, _ := record["status"].(string)
		switch status {
		case "completed":
			return g.checkFindings(ctx, id, out)
		case "waiting", "pending", "running":
			if err := wait(ctx, g.pollInterval); err != nil {
				return err
			}
		case "failed", "cancelled":
			return fmt.Errorf("scan %s", status)
		default:
			return errors.New("unexpected scan status; see the scan link above")
		}
	}
}

func (g *gate) checkFindings(ctx context.Context, id string, out io.Writer) error {
	query := url.Values{"scan_id": {id}, "status": {"open"}, "first": {"1"}}
	page, err := g.read(ctx, "/findings?"+query.Encode())
	if err != nil {
		return fmt.Errorf("read findings: %w", err)
	}
	items, ok := page["items"].([]any)
	more, present := page["has_next_page"]
	// Counts must be integers; reject even ambiguous zero representations.
	total := page["total"]
	if !ok || len(items) != 0 || (present && more != false) || page["end_cursor"] != nil || (total != nil && total != json.Number("0")) {
		return fmt.Errorf("could not confirm zero open findings for %s", g.sha)
	}
	fmt.Fprintf(out, "Scan completed with zero open findings for %s.\n", g.sha)
	return nil
}

func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Only reads can be retried. A lost POST response may already have started a scan.
func (g *gate) read(ctx context.Context, path string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for attempt := 0; ; attempt++ {
		record, retry, err := g.request(ctx, http.MethodGet, path, nil)
		if !retry || attempt == 3 {
			return record, err
		}
		if err := wait(ctx, g.backoff<<attempt); err != nil {
			return nil, err
		}
	}
}

func (g *gate) request(ctx context.Context, method, path string, payload []byte) (map[string]any, bool, error) {
	req, err := http.NewRequestWithContext(ctx, method, g.api+path, bytes.NewReader(payload))
	if err != nil {
		return nil, false, errors.New("invalid scan request")
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	// Never print transport diagnostics or API bodies: either can echo credentials.
	if err != nil {
		return nil, method == http.MethodGet, errors.New("scan request failed")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return nil, method == http.MethodGet, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	record, err := decode(resp.Body)
	return record, false, err
}

// Require a single object with unambiguous top-level fields. Unmarshal into
// a struct would silently accept repeated or case-insensitive keys.
func decode(body io.Reader) (map[string]any, error) {
	d := json.NewDecoder(body)
	d.UseNumber()
	invalid := errors.New("invalid scan response")
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, invalid
	}
	record := make(map[string]any)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if _, exists := record[name]; err != nil || !ok || exists {
			return nil, invalid
		}
		var value any
		if err := d.Decode(&value); err != nil {
			return nil, invalid
		}
		record[name] = value
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	return record, nil
}
