package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"log"
	"net/http"
	"os"
	"time"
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
func loadCachedSession(baseURL, username string) *cachedSession {
	data, err := ioutil.ReadFile(sessionCacheFile)
	if err != nil {
		return nil
	}

	var session cachedSession
	if err := json.Unmarshal(data, &session); err != nil {
		return nil
	}

	// Validate the cached session matches current config
	if session.BaseURL != baseURL || session.Username != username {
		return nil
	}

	// Access tokens expire after 30min; consider stale after 25min
	if time.Now().Unix()-session.CreatedAt > 25*60 {
		return nil
	}

	return &session
}

// saveCachedSession persists the session to disk for reuse.
func saveCachedSession(accessToken, baseURL, username string) {
	session := cachedSession{
		AccessToken: accessToken,
		BaseURL:     baseURL,
		Username:    username,
		CreatedAt:   time.Now().Unix(),
	}
	data, err := json.Marshal(session)
	if err != nil {
		return
	}
	_ = ioutil.WriteFile(sessionCacheFile, data, 0600)
}

func (c *Client) Authenticate(ctx context.Context, username, password string) error {
	// Try cached session first
	if cached := loadCachedSession(c.baseURL, username); cached != nil {
		log.Println("[PARAGON-PROVIDER] Using cached session from", sessionCacheFile)
		c.accessToken = cached.AccessToken
		c.username = username
		c.password = password
		return nil
	}

	log.Println("[PARAGON-PROVIDER] No valid cached session, authenticating...")
	err := c.doAuthenticate(ctx, username, password, true)
	if err != nil {
		return err
	}

	log.Println("[PARAGON-PROVIDER] Authentication successful")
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
	jsonBody, _ := json.Marshal(body)

	// Use a plain http.Client (no retryablehttp) so we don't auto-retry on 429
	plainClient := &http.Client{Timeout: 30 * time.Second}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := plainClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		if allowRetry {
			log.Println("[PARAGON-PROVIDER] Got 429 (rate limited), waiting 60s before retry...")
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
	saveCachedSession(c.accessToken, c.baseURL, username)

	return nil
}

// Logout calls POST /auth/logout to clean up the server-side session.
func (c *Client) Logout(ctx context.Context) error {
	if c.accessToken == "" {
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
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		log.Printf("[PARAGON-PROVIDER] POST /auth/logout -> HTTP %d (session cleaned up)", resp.StatusCode)
	} else {
		log.Printf("[PARAGON-PROVIDER] POST /auth/logout -> HTTP %d (logout may have failed)", resp.StatusCode)
	}

	// Remove cached session file
	_ = os.Remove(sessionCacheFile)

	c.accessToken = ""
	return nil
}
