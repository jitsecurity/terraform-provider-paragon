package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const sessionCacheFile = "/tmp/paragon-session.json"

type Client struct {
	baseURL     string
	httpClient  *http.Client
	accessToken string
	username    string
	password    string
}

func NewClient(baseURL string) *Client {
	return &Client{
		baseURL:    baseURL,
		httpClient: &http.Client{},
	}
}

type AuthResponse struct {
	AccessToken string `json:"accessToken"`
}

type cachedSession struct {
	AccessToken string `json:"access_token"`
	BaseURL     string `json:"base_url"`
	Username    string `json:"username"`
	CreatedAt   int64  `json:"created_at"`
}

// loadCachedSession attempts to load a cached session from disk.
// Returns nil if no valid cached session exists.
func loadCachedSession(ctx context.Context, baseURL, username string) *cachedSession {
	data, err := os.ReadFile(sessionCacheFile)
	if err != nil {
		tflog.Debug(ctx, "No cached session file found", map[string]any{"path": sessionCacheFile})
		return nil
	}

	var session cachedSession
	if err := json.Unmarshal(data, &session); err != nil {
		tflog.Warn(ctx, "Failed to parse cached session file, will re-authenticate", map[string]any{"error": err.Error()})
		return nil
	}

	if session.BaseURL != baseURL || session.Username != username {
		tflog.Debug(ctx, "Cached session does not match current config, will re-authenticate")
		return nil
	}

	ageSeconds := time.Now().Unix() - session.CreatedAt
	// Access tokens expire after 30min; consider stale after 25min
	if ageSeconds > 25*60 {
		tflog.Info(ctx, "Cached session expired, will re-authenticate", map[string]any{"age_seconds": ageSeconds})
		return nil
	}

	tflog.Debug(ctx, "Found valid cached session", map[string]any{"age_seconds": ageSeconds})
	return &session
}

// saveCachedSession persists the session to disk for reuse.
func saveCachedSession(ctx context.Context, accessToken, baseURL, username string) {
	session := cachedSession{
		AccessToken: accessToken,
		BaseURL:     baseURL,
		Username:    username,
		CreatedAt:   time.Now().Unix(),
	}
	data, err := json.Marshal(session)
	if err != nil {
		tflog.Warn(ctx, "Failed to marshal session for caching", map[string]any{"error": err.Error()})
		return
	}
	if err := os.WriteFile(sessionCacheFile, data, 0600); err != nil {
		tflog.Warn(ctx, "Failed to write session cache file", map[string]any{"error": err.Error()})
		return
	}
	tflog.Info(ctx, "Session cached to disk for reuse", map[string]any{"path": sessionCacheFile})
}

func (c *Client) Authenticate(ctx context.Context, username, password string) error {
	// Try cached session first
	if cached := loadCachedSession(ctx, c.baseURL, username); cached != nil {
		tflog.Info(ctx, "Using cached session (skipping login)", map[string]any{"cache_file": sessionCacheFile})
		c.accessToken = cached.AccessToken
		c.username = username
		c.password = password
		return nil
	}

	tflog.Info(ctx, "No valid cached session, authenticating with Paragon API...")
	err := c.doAuthenticate(ctx, username, password, true)
	if err != nil {
		tflog.Error(ctx, "Authentication failed", map[string]any{"error": err.Error()})
		return err
	}

	tflog.Info(ctx, "Authentication successful")
	return nil
}

// doAuthenticate performs the actual HTTP login. If allowRetry is true and
// a 429 is received, it waits 60s and retries once.
func (c *Client) doAuthenticate(ctx context.Context, username, password string, allowRetry bool) error {
	url := fmt.Sprintf("%s/auth/login/email", c.baseURL)
	body := map[string]string{
		"username": username,
		"password": password,
	}
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal auth payload: %w", err)
	}

	// Use a plain http.Client (no retryablehttp) so we don't auto-retry on 429
	plainClient := &http.Client{Timeout: 30 * time.Second}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	tflog.Debug(ctx, "Sending auth request", map[string]any{"url": url, "allow_retry": allowRetry})

	resp, err := plainClient.Do(req)
	if err != nil {
		return err
	}
	defer closeBody(ctx, resp)

	tflog.Debug(ctx, "Auth response received", map[string]any{"status_code": resp.StatusCode})

	if resp.StatusCode == http.StatusTooManyRequests {
		if allowRetry {
			tflog.Warn(ctx, "Got 429 (rate limited) on auth, waiting 60s before single retry...")
			time.Sleep(60 * time.Second)
			return c.doAuthenticate(ctx, username, password, false)
		}
		return fmt.Errorf("authentication rate limited (429) even after retry")
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("authentication failed with status code: %d", resp.StatusCode)
	}

	var authResp AuthResponse
	err = json.NewDecoder(resp.Body).Decode(&authResp)
	if err != nil {
		return err
	}

	c.accessToken = authResp.AccessToken
	c.username = username
	c.password = password

	// Cache the session for reuse by other Terraform provider instances
	saveCachedSession(ctx, c.accessToken, c.baseURL, username)

	return nil
}

// Logout calls POST /auth/logout to clean up the server-side session.
func (c *Client) Logout(ctx context.Context) error {
	if c.accessToken == "" {
		tflog.Debug(ctx, "No access token, skipping logout")
		return nil
	}

	url := fmt.Sprintf("%s/auth/logout", c.baseURL)
	req, err := http.NewRequestWithContext(ctx, "POST", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("logout request failed: %w", err)
	}
	defer closeBody(ctx, resp)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		tflog.Info(ctx, "Session logout successful", map[string]any{"status_code": resp.StatusCode})
	} else {
		tflog.Warn(ctx, "Session logout may have failed", map[string]any{"status_code": resp.StatusCode})
	}

	// Remove cached session file
	err = os.Remove(sessionCacheFile)
	if err != nil {
		tflog.Warn(ctx, "Failed to remove session cache file", map[string]any{"error": err.Error()})
	}

	c.accessToken = ""
	return nil
}
