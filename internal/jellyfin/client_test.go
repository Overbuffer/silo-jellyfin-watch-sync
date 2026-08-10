package jellyfin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewClientRejectsUnsafeBaseURL(t *testing.T) {
	for _, raw := range []string{"", "jellyfin.local", "http://jellyfin.local", "ftp://jellyfin.local", "https://user:pass@jellyfin.local", "https://jellyfin.local?q=token", "https://jellyfin.local#fragment"} {
		t.Run(raw, func(t *testing.T) {
			if _, err := NewClient(raw, "token", nil); err == nil {
				t.Fatalf("NewClient(%q) succeeded", raw)
			}
		})
	}
}

func TestCurrentUserUsesHeaderCredential(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Emby-Token"); got != "secret-token" {
			t.Fatalf("token header = %q", got)
		}
		if r.URL.RawQuery != "" {
			t.Fatalf("credential leaked in query: %q", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(User{ID: "user-1", Name: "Alice"})
	}))
	defer upstream.Close()

	client, err := NewClient(upstream.URL, "secret-token", upstream.Client())
	if err != nil {
		t.Fatal(err)
	}
	user, err := client.CurrentUser(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if user.ID != "user-1" || user.Name != "Alice" {
		t.Fatalf("user = %#v", user)
	}
}

func TestClientDoesNotForwardCredentialAcrossRedirect(t *testing.T) {
	targetCalls := 0
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetCalls++
	}))
	defer target.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()

	client, err := NewClient(origin.URL, "secret-token", origin.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.CurrentUser(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusFound {
		t.Fatalf("error = %#v", err)
	}
	if targetCalls != 0 {
		t.Fatalf("redirect target received %d requests", targetCalls)
	}
}

func TestResolveItemRequiresExactStableID(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Items" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if got := r.URL.Query().Get("AnyProviderIdEquals"); got != "Imdb.tt123" {
			t.Fatalf("provider filter = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []Item{
			{ID: "wrong", ProviderIDs: map[string]string{"Imdb": "tt999"}},
			{ID: "right", ProviderIDs: map[string]string{"Imdb": "tt123"}, UserData: UserData{Played: true}},
		}})
	}))
	defer upstream.Close()

	client, _ := NewClient(upstream.URL, "token", upstream.Client())
	item, err := client.ResolveItem(context.Background(), MediaRef{
		Kind: "Movie", Title: "Example", ExternalIDs: map[string]string{"imdb": "tt123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if item.ID != "right" || !item.UserData.Played {
		t.Fatalf("item = %#v", item)
	}
}

func TestResolveItemRejectsAmbiguousAndMissingIdentity(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []Item{
			{ID: "one", ProviderIDs: map[string]string{"Tmdb": "42"}},
			{ID: "two", ProviderIDs: map[string]string{"Tmdb": "42"}},
		}})
	}))
	defer upstream.Close()
	client, _ := NewClient(upstream.URL, "token", upstream.Client())

	_, err := client.ResolveItem(context.Background(), MediaRef{Kind: "Movie", ExternalIDs: map[string]string{"tmdb": "42"}})
	if !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("ambiguous error = %v", err)
	}
	_, err = client.ResolveItem(context.Background(), MediaRef{Kind: "Movie"})
	if !errors.Is(err, ErrNoStableIdentifier) {
		t.Fatalf("missing ID error = %v", err)
	}
}

func TestSetPlayedIsConvergent(t *testing.T) {
	var methods []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.URL.Path != "/UserPlayedItems/deadbeef" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if _, present := r.URL.Query()["DatePlayed"]; present {
			t.Fatal("DatePlayed must be omitted because Jellyfin increments PlayCount")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	client, _ := NewClient(upstream.URL, "token", upstream.Client())

	if err := client.SetPlayed(context.Background(), "deadbeef", true); err != nil {
		t.Fatal(err)
	}
	if err := client.SetPlayed(context.Background(), "deadbeef", false); err != nil {
		t.Fatal(err)
	}
	if len(methods) != 2 || methods[0] != http.MethodPost || methods[1] != http.MethodDelete {
		t.Fatalf("methods = %#v", methods)
	}
}

func TestAPIErrorDoesNotExposeResponseBody(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"token":"must-not-leak"}`))
	}))
	defer upstream.Close()
	client, _ := NewClient(upstream.URL, "token", upstream.Client())

	_, err := client.CurrentUser(context.Background())
	if err == nil || stringsContains(err.Error(), "must-not-leak") {
		t.Fatalf("unsafe error = %v", err)
	}
}

func TestDirectJellyfinItemIDRejectsPathCharacters(t *testing.T) {
	client, _ := NewClient("https://jellyfin.example", "token", nil)
	_, err := client.ResolveItem(context.Background(), MediaRef{ExternalIDs: map[string]string{"jellyfin": "id/part"}})
	if err == nil {
		t.Fatal("unsafe direct item ID was accepted")
	}
}

func stringsContains(value, fragment string) bool {
	return len(fragment) > 0 && strings.Index(value, fragment) >= 0
}
