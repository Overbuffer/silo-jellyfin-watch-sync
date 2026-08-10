package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestManifestDeclaresExportOnlyAPIKeyProvider(t *testing.T) {
	manifest, err := publicmanifest.Load(manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.GetPluginId() != "com.overbuffer.jellyfin-watch-sync" {
		t.Fatalf("plugin ID = %q", manifest.GetPluginId())
	}
	capability := manifest.GetCapabilities()[0].GetWatchSyncProvider()
	if !capability.GetExportWatched() || !capability.GetExportUnwatched() {
		t.Fatal("watched/unwatched export is not enabled")
	}
	if capability.GetImportWatched() || capability.GetImportProgress() {
		t.Fatal("unimplemented import was advertised")
	}
	if capability.GetMaxBatchSize() != maxBatchSize {
		t.Fatalf("manifest max batch size = %d, handler limit = %d", capability.GetMaxBatchSize(), maxBatchSize)
	}
	methods := capability.GetAuthMethods()
	if len(methods) != 1 || methods[0] != pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY {
		t.Fatalf("auth methods = %#v", methods)
	}
}

func TestExchangeAPIKeyBindsCredentialToUserAndServer(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/Me" || r.Header.Get("X-Emby-Token") != "user-token" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "user-1", "Name": "Alice"})
	}))
	defer upstream.Close()

	srv := &server{httpClient: upstream.Client()}
	response, err := srv.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		ApiKey: " user-token ",
		ProviderConfig: &pluginv1.WatchSyncProviderConfig{Values: map[string]string{
			"jellyfin.base_url": upstream.URL + "/",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault() != nil {
		t.Fatalf("fault = %#v", response.GetFault())
	}
	if response.GetAccount().GetExternalSubject() != "user-1" {
		t.Fatalf("account = %#v", response.GetAccount())
	}
	credentials := response.GetCredentials()
	if credentials.GetAccessToken() != "user-token" || credentials.GetSecretAttributes()["user_id"] != "user-1" {
		t.Fatalf("credentials were not bound to user: %#v", credentials)
	}
	if credentials.GetSecretAttributes()["base_url"] != upstream.URL {
		t.Fatalf("base URL = %q", credentials.GetSecretAttributes()["base_url"])
	}
	if credentials.GetSecretAttributes()["schema_version"] != credentialSchemaVersion {
		t.Fatalf("schema version = %q", credentials.GetSecretAttributes()["schema_version"])
	}
}

func TestExchangeAPIKeyClassifiesInvalidCredential(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()
	srv := &server{httpClient: upstream.Client()}
	response, err := srv.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{
		ApiKey: "bad-token",
		ProviderConfig: &pluginv1.WatchSyncProviderConfig{Values: map[string]string{
			"jellyfin.base_url": upstream.URL,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL {
		t.Fatalf("fault = %#v", response.GetFault())
	}
}

func TestGetAccountRejectsIdentityChange(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "user-2", "Name": "Mallory"})
	}))
	defer upstream.Close()
	srv := &server{httpClient: upstream.Client()}
	response, err := srv.GetAccount(context.Background(), &pluginv1.WatchSyncGetAccountRequest{Context: authenticatedContext(upstream.URL, "user-1")})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED {
		t.Fatalf("fault = %#v", response.GetFault())
	}
}

func TestApplyEventsMarksWatchedWithoutPlayCountIncrement(t *testing.T) {
	postCalls := 0
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/Users/Me":
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "user-1", "Name": "Alice"})
		case r.Method == http.MethodGet && r.URL.Path == "/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{
				"Id": "deadbeef", "Type": "Movie", "ProviderIds": map[string]string{"Tmdb": "42"},
				"UserData": map[string]bool{"Played": false},
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/UserPlayedItems/deadbeef":
			postCalls++
			if r.URL.Query().Has("DatePlayed") {
				t.Fatal("DatePlayed would increment Jellyfin PlayCount on retry")
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
	}))
	defer upstream.Close()

	response := applyOne(t, upstream, pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED)
	if response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED || postCalls != 1 {
		t.Fatalf("response=%#v postCalls=%d", response, postCalls)
	}
}

func TestApplyEventsReturnsNoChangeForConvergedState(t *testing.T) {
	mutationCalls := 0
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/Me" {
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "user-1", "Name": "Alice"})
			return
		}
		if r.URL.Path != "/Items" {
			mutationCalls++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{
			"Id": "deadbeef", "Type": "Movie", "ProviderIds": map[string]string{"Tmdb": "42"},
			"UserData": map[string]bool{"Played": true},
		}}})
	}))
	defer upstream.Close()

	response := applyOne(t, upstream, pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED)
	if response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE || mutationCalls != 0 {
		t.Fatalf("response=%#v mutationCalls=%d", response, mutationCalls)
	}
}

func TestApplyEventsMarksUnwatchedForAuthenticatedUserOnly(t *testing.T) {
	deleteCalls := 0
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("userId") {
			t.Fatal("plugin must not accept a target Jellyfin user ID")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/Users/Me":
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "user-1", "Name": "Alice"})
		case r.Method == http.MethodGet && r.URL.Path == "/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{
				"Id": "deadbeef", "Type": "Movie", "ProviderIds": map[string]string{"Tmdb": "42"},
				"UserData": map[string]bool{"Played": true},
			}}})
		case r.Method == http.MethodDelete && r.URL.Path == "/UserPlayedItems/deadbeef":
			deleteCalls++
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
	}))
	defer upstream.Close()

	response := applyOne(t, upstream, pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED)
	if response.GetResults()[0].GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED || deleteCalls != 1 {
		t.Fatalf("response=%#v deleteCalls=%d", response, deleteCalls)
	}
}

func TestAuthenticatedClientRejectsFutureCredentialSchema(t *testing.T) {
	authContext := authenticatedContext("https://jellyfin.example", "user-1")
	authContext.Credentials.SecretAttributes["schema_version"] = "999"
	_, _, fault := (&server{}).authenticatedClient(authContext)
	if fault.GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST {
		t.Fatalf("fault = %#v", fault)
	}
}

func TestApplyEventsRejectsMediaWithoutStableID(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/Me" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "user-1", "Name": "Alice"})
	}))
	defer upstream.Close()
	srv := &server{httpClient: upstream.Client()}
	response, err := srv.ApplyEvents(context.Background(), &pluginv1.WatchSyncApplyEventsRequest{
		Context: authenticatedContext(upstream.URL, "user-1"),
		Events: []*pluginv1.WatchSyncEvent{{
			EventId:   "event-1",
			Operation: pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED,
			Media:     &pluginv1.WatchSyncMedia{MediaType: pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := response.GetResults()[0]
	if result.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED ||
		result.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST {
		t.Fatalf("result = %#v", result)
	}
}

func TestApplyEventsRejectsOversizedBatchBeforeNetwork(t *testing.T) {
	request := watchedRequest("https://jellyfin.example")
	request.Events = make([]*pluginv1.WatchSyncEvent, maxBatchSize+1)
	response, err := (&server{}).ApplyEvents(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST {
		t.Fatalf("fault = %#v", response.GetFault())
	}
}

func TestApplyEventsRejectsIdentityChangeBeforeMutation(t *testing.T) {
	mutationCalls := 0
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/Me" {
			mutationCalls++
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "user-2", "Name": "Mallory"})
	}))
	defer upstream.Close()
	srv := &server{httpClient: upstream.Client()}
	response, err := srv.ApplyEvents(context.Background(), watchedRequest(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED || mutationCalls != 0 {
		t.Fatalf("response=%#v mutationCalls=%d", response, mutationCalls)
	}
}

func TestApplyEventsPromotesCredentialFailureToBatchFault(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()
	srv := &server{httpClient: upstream.Client()}
	response, err := srv.ApplyEvents(context.Background(), watchedRequest(upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL || len(response.GetResults()) != 0 {
		t.Fatalf("response = %#v", response)
	}
}

func applyOne(t *testing.T, upstream *httptest.Server, operation pluginv1.WatchSyncOperation) *pluginv1.WatchSyncApplyEventsResponse {
	t.Helper()
	request := watchedRequest(upstream.URL)
	request.Events[0].Operation = operation
	srv := &server{httpClient: upstream.Client()}
	response, err := srv.ApplyEvents(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFault() != nil {
		t.Fatalf("fault = %#v", response.GetFault())
	}
	return response
}

func watchedRequest(baseURL string) *pluginv1.WatchSyncApplyEventsRequest {
	return &pluginv1.WatchSyncApplyEventsRequest{
		Context: authenticatedContext(baseURL, "user-1"),
		Events: []*pluginv1.WatchSyncEvent{{
			EventId:   "event-1",
			Operation: pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED,
			Media: &pluginv1.WatchSyncMedia{
				MediaType:   pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
				Title:       "Example",
				ExternalIds: map[string]string{"tmdb": "42"},
			},
		}},
	}
}

func authenticatedContext(baseURL, userID string) *pluginv1.WatchSyncAuthenticatedContext {
	return &pluginv1.WatchSyncAuthenticatedContext{
		Credentials: &pluginv1.WatchSyncCredentials{
			AccessToken: "user-token",
			SecretAttributes: map[string]string{
				"base_url":       baseURL,
				"schema_version": credentialSchemaVersion,
				"user_id":        userID,
			},
		},
	}
}
