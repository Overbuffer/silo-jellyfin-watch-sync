package jellyfin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxResponseBytes = 2 << 20

var (
	ErrAmbiguous          = errors.New("multiple Jellyfin items matched stable provider IDs")
	ErrNoStableIdentifier = errors.New("media has no supported stable provider ID")
	ErrNotFound           = errors.New("no Jellyfin item matched stable provider IDs")
)

type APIError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("Jellyfin request failed with HTTP status %d", e.Status)
}

type User struct {
	ID   string `json:"Id"`
	Name string `json:"Name"`
}

type UserData struct {
	Played bool `json:"Played"`
}

type Item struct {
	ID          string            `json:"Id"`
	Name        string            `json:"Name"`
	Type        string            `json:"Type"`
	ProviderIDs map[string]string `json:"ProviderIds"`
	UserData    UserData          `json:"UserData"`
}

type MediaRef struct {
	Kind        string
	Title       string
	ExternalIDs map[string]string
}

type Client struct {
	baseURL    *url.URL
	token      string
	httpClient *http.Client
}

func NewClient(rawBaseURL, token string, httpClient *http.Client) (*Client, error) {
	baseURL, err := normalizeBaseURL(rawBaseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("Jellyfin access token is required")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	guardedClient := *httpClient
	guardedClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{baseURL: baseURL, token: strings.TrimSpace(token), httpClient: &guardedClient}, nil
}

func normalizeBaseURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, errors.New("Jellyfin URL is invalid")
	}
	if parsed.Scheme != "https" || parsed.Host == "" {
		return nil, errors.New("Jellyfin URL must be an absolute HTTPS URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("Jellyfin URL must not contain credentials, query, or fragment")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed, nil
}

func (c *Client) BaseURL() string {
	return c.baseURL.String()
}

func (c *Client) CurrentUser(ctx context.Context) (User, error) {
	var user User
	if err := c.doJSON(ctx, http.MethodGet, "/Users/Me", nil, &user); err != nil {
		return User{}, err
	}
	if user.ID == "" || user.Name == "" {
		return User{}, errors.New("Jellyfin returned an incomplete user identity")
	}
	return user, nil
}

func (c *Client) ResolveItem(ctx context.Context, media MediaRef) (Item, error) {
	if itemID := strings.TrimSpace(media.ExternalIDs["jellyfin"]); itemID != "" {
		return c.getItem(ctx, itemID)
	}

	provider, value, ok := preferredProviderID(media.ExternalIDs)
	if !ok {
		return Item{}, ErrNoStableIdentifier
	}
	query := url.Values{
		"Recursive":              {"true"},
		"IncludeItemTypes":       {media.Kind},
		"Fields":                 {"ProviderIds"},
		"EnableUserData":         {"true"},
		"EnableTotalRecordCount": {"true"},
		"Limit":                  {"20"},
		"AnyProviderIdEquals":    {provider + "." + value},
	}
	if title := strings.TrimSpace(media.Title); title != "" {
		query.Set("SearchTerm", title)
	}

	var result struct {
		Items []Item `json:"Items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/Items", query, &result); err != nil {
		return Item{}, err
	}

	matches := make([]Item, 0, 1)
	for _, item := range result.Items {
		if strings.EqualFold(item.ProviderIDs[provider], value) {
			matches = append(matches, item)
		}
	}
	switch len(matches) {
	case 0:
		return Item{}, ErrNotFound
	case 1:
		return matches[0], nil
	default:
		return Item{}, ErrAmbiguous
	}
}

func (c *Client) getItem(ctx context.Context, itemID string) (Item, error) {
	if !validJellyfinID(itemID) {
		return Item{}, fmt.Errorf("%w: Jellyfin item ID is invalid", ErrNoStableIdentifier)
	}
	var item Item
	path := "/Items/" + itemID
	if err := c.doJSON(ctx, http.MethodGet, path, url.Values{"EnableUserData": {"true"}}, &item); err != nil {
		return Item{}, err
	}
	if item.ID == "" {
		return Item{}, ErrNotFound
	}
	return item, nil
}

func preferredProviderID(ids map[string]string) (string, string, bool) {
	for _, provider := range []string{"Imdb", "Tmdb", "Tvdb"} {
		value := strings.TrimSpace(ids[strings.ToLower(provider)])
		if value != "" {
			return provider, value, true
		}
	}
	return "", "", false
}

func (c *Client) SetPlayed(ctx context.Context, itemID string, played bool) error {
	if !validJellyfinID(itemID) {
		return errors.New("Jellyfin item ID is invalid")
	}
	method := http.MethodPost
	if !played {
		method = http.MethodDelete
	}
	// DatePlayed is deliberately omitted. Jellyfin increments PlayCount when it
	// is supplied, which would violate Silo's at-least-once idempotency contract.
	return c.doJSON(ctx, method, "/UserPlayedItems/"+itemID, nil, nil)
}

func validJellyfinID(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') && (char < 'A' || char > 'F') && char != '-' {
			return false
		}
	}
	return true
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, target any) error {
	endpoint := *c.baseURL
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + path
	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("build Jellyfin request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Emby-Token", c.token)

	response, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("send Jellyfin request: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &APIError{Status: response.StatusCode, RetryAfter: parseRetryAfter(response.Header.Get("Retry-After"))}
	}
	if target == nil || response.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxResponseBytes))
		return nil
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, maxResponseBytes))
	if err := decoder.Decode(target); err != nil {
		return errors.New("Jellyfin returned an invalid JSON response")
	}
	return nil
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if seconds, err := time.ParseDuration(raw + "s"); err == nil && seconds >= 0 {
		return seconds
	}
	if deadline, err := http.ParseTime(raw); err == nil {
		return max(time.Until(deadline), 0)
	}
	return 0
}
