package controller

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// No request to a Git host is worth waiting longer for.
var httpClient = &http.Client{Timeout: time.Minute}

// github makes the few REST calls needed to open, update and inspect pull requests.
type github struct{ api, token, owner, repo string }

// githubAPI returns the API base for a repository URL.
func githubAPI(override, repoURL string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil {
		return "", err
	}
	switch {
	case override != "":
		return override, nil
	case u.Host == "github.com":
		return "https://api.github.com", nil
	}
	return "https://" + u.Host + "/api/v3", nil // GitHub Enterprise Server
}

func newGitHub(api, repoURL, token string) (*github, error) {
	u, err := url.Parse(repoURL)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return nil, fmt.Errorf("cannot read owner/repo from repoURL %q", repoURL)
	}
	return &github{api: api, token: token, owner: parts[len(parts)-2], repo: strings.TrimSuffix(parts[len(parts)-1], ".git")}, nil
}

func call(ctx context.Context, method, url, bearer string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub %s %s: %s: %.200s", method, req.URL.Path, resp.Status, data)
	}
	return json.Unmarshal(data, out)
}

func (g *github) do(ctx context.Context, method, path string, in, out any) error {
	return call(ctx, method, fmt.Sprintf("%s/repos/%s/%s%s", g.api, g.owner, g.repo, path), g.token, in, out)
}

type pullRequest struct {
	Number   int        `json:"number"`
	HTMLURL  string     `json:"html_url"`
	State    string     `json:"state"`
	Merged   bool       `json:"merged"`
	ClosedAt *time.Time `json:"closed_at"`
}

// ensurePR updates the open pull request for the head branch, or opens one.
func (g *github) ensurePR(ctx context.Context, head, base, title, body string) (pullRequest, error) {
	var open []pullRequest
	q := url.Values{"state": {"open"}, "head": {g.owner + ":" + head}, "base": {base}}
	if err := g.do(ctx, "GET", "/pulls?"+q.Encode(), nil, &open); err != nil {
		return pullRequest{}, err
	}
	var pr pullRequest
	if len(open) > 0 {
		err := g.do(ctx, "PATCH", fmt.Sprintf("/pulls/%d", open[0].Number), map[string]string{"title": title, "body": body}, &pr)
		return pr, err
	}
	err := g.do(ctx, "POST", "/pulls", map[string]string{"title": title, "body": body, "head": head, "base": base}, &pr)
	return pr, err
}

func (g *github) addLabels(ctx context.Context, number int, labels []string) error {
	var ignored any
	return g.do(ctx, "POST", fmt.Sprintf("/issues/%d/labels", number), map[string][]string{"labels": labels}, &ignored)
}

// pullURL turns a pull request's page URL (.../owner/repo/pull/123) into its API URL.
// Owner and repository come from the URL, not from the binding: the binding may have moved,
// and the number means nothing in another repository.
func (g *github) pullURL(prURL string) (string, error) {
	u, err := url.Parse(prURL)
	if err != nil {
		return "", err
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	n := len(parts)
	if n < 4 || parts[n-2] != "pull" || parts[n-1] == "" || strings.Trim(parts[n-1], "0123456789") != "" {
		return "", fmt.Errorf("cannot parse pull request URL %q", prURL)
	}
	return fmt.Sprintf("%s/repos/%s/%s/pulls/%s", g.api, parts[n-4], parts[n-3], parts[n-1]), nil
}

// state returns the current state of a pull request.
func (g *github) state(ctx context.Context, prURL string) (pullRequest, error) {
	var pr pullRequest
	api, err := g.pullURL(prURL)
	if err != nil {
		return pr, err
	}
	return pr, call(ctx, "GET", api, g.token, nil, &pr)
}

// close closes a pull request that has nothing left to propose.
func (g *github) close(ctx context.Context, prURL string) error {
	api, err := g.pullURL(prURL)
	if err != nil {
		return err
	}
	var ignored pullRequest
	return call(ctx, "PATCH", api, g.token, map[string]string{"state": "closed"}, &ignored)
}

// appToken exchanges GitHub App credentials for a short-lived installation token.
func appToken(ctx context.Context, api, appID, installationID string, privateKeyPEM []byte, now time.Time) (string, error) {
	block, _ := pem.Decode(privateKeyPEM)
	if block == nil {
		return "", fmt.Errorf("GitHub App private key is not PEM")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		key, _ = k.(*rsa.PrivateKey)
	}
	if key == nil {
		return "", fmt.Errorf("GitHub App private key is not an RSA key")
	}
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	// iat is backdated to tolerate clock drift; GitHub allows at most 10 minutes of lifetime.
	unsigned := enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." +
		enc(map[string]any{"iss": appID, "iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix()})
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	jwt := unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
	var out struct {
		Token string `json:"token"`
	}
	err = call(ctx, "POST", fmt.Sprintf("%s/app/installations/%s/access_tokens", api, url.PathEscape(installationID)), jwt, nil, &out)
	if err == nil && out.Token == "" {
		err = fmt.Errorf("GitHub returned no installation token")
	}
	return out.Token, err
}
