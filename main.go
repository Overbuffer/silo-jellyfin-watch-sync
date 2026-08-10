package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/Overbuffer/silo-jellyfin-watch-sync/internal/jellyfin"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimedefault"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	credentialSchemaVersion = "1"
	maxBatchSize            = 25
)

var version string

//go:embed manifest.json
var manifestJSON []byte

type server struct {
	runtimedefault.Server
	pluginv1.UnimplementedWatchSyncProviderServer

	manifest   *pluginv1.PluginManifest
	httpClient *http.Client
}

func (s *server) GetManifest(context.Context, *pluginv1.GetManifestRequest) (*pluginv1.GetManifestResponse, error) {
	return &pluginv1.GetManifestResponse{Manifest: s.manifest}, nil
}

func (s *server) InitAuthorize(context.Context, *pluginv1.WatchSyncInitAuthorizeRequest) (*pluginv1.WatchSyncInitAuthorizeResponse, error) {
	return &pluginv1.WatchSyncInitAuthorizeResponse{Fault: unsupportedAuthFault()}, nil
}

func (s *server) ExchangeCode(context.Context, *pluginv1.WatchSyncExchangeCodeRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	return &pluginv1.WatchSyncCredentialResponse{Fault: unsupportedAuthFault()}, nil
}

func (s *server) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	baseURL := providerBaseURL(req.GetProviderConfig())
	client, err := jellyfin.NewClient(baseURL, req.GetApiKey(), s.httpClient)
	if err != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: invalidRequestFault(err)}, nil
	}
	user, err := client.CurrentUser(ctx)
	if err != nil {
		return &pluginv1.WatchSyncCredentialResponse{Fault: faultFromError(err)}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: &pluginv1.WatchSyncCredentials{
			AccessToken: strings.TrimSpace(req.GetApiKey()),
			TokenType:   "JellyfinAccessToken",
			SecretAttributes: map[string]string{
				"base_url":       client.BaseURL(),
				"schema_version": credentialSchemaVersion,
				"user_id":        user.ID,
			},
		},
		Account: accountProto(user),
	}, nil
}

func (s *server) RefreshCredentials(context.Context, *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	return &pluginv1.WatchSyncCredentialResponse{Fault: &pluginv1.WatchSyncFault{
		Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
		SafeMessage: "Jellyfin access tokens cannot be refreshed; reconnect the account",
	}}, nil
}

func (s *server) GetAccount(ctx context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	client, expectedUserID, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: fault}, nil
	}
	user, err := client.CurrentUser(ctx)
	if err != nil {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: faultFromError(err)}, nil
	}
	if user.ID != expectedUserID {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: identityMismatchFault()}, nil
	}
	return &pluginv1.WatchSyncGetAccountResponse{Account: accountProto(user)}, nil
}

func (s *server) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	if len(req.GetEvents()) == 0 {
		return &pluginv1.WatchSyncApplyEventsResponse{}, nil
	}
	if len(req.GetEvents()) > maxBatchSize {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: invalidRequestFault(fmt.Errorf("watch-sync batch exceeds maximum of %d events", maxBatchSize))}, nil
	}
	client, expectedUserID, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: fault}, nil
	}
	user, err := client.CurrentUser(ctx)
	if err != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: faultFromError(err)}, nil
	}
	if user.ID != expectedUserID {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: identityMismatchFault()}, nil
	}

	results := make([]*pluginv1.WatchSyncApplyResult, 0, len(req.GetEvents()))
	for _, event := range req.GetEvents() {
		result, connectionFault := applyEvent(ctx, client, event)
		if connectionFault != nil {
			return &pluginv1.WatchSyncApplyEventsResponse{Fault: connectionFault}, nil
		}
		results = append(results, result)
	}
	return &pluginv1.WatchSyncApplyEventsResponse{Results: results}, nil
}

func (s *server) ListRemoteState(context.Context, *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	// Import is intentionally not advertised by the v0.1 manifest. Returning an
	// empty complete snapshot keeps the mandatory RPC deterministic if probed.
	return &pluginv1.WatchSyncListRemoteStateResponse{
		CompleteSnapshot: true,
		NextCursor:       "export-only-v1",
	}, nil
}

func (s *server) authenticatedClient(auth *pluginv1.WatchSyncAuthenticatedContext) (*jellyfin.Client, string, *pluginv1.WatchSyncFault) {
	if auth == nil || auth.GetCredentials() == nil {
		return nil, "", invalidRequestFault(errors.New("Jellyfin credentials are missing"))
	}
	credentials := auth.GetCredentials()
	attributes := credentials.GetSecretAttributes()
	if schemaVersion := strings.TrimSpace(attributes["schema_version"]); schemaVersion != "" && schemaVersion != credentialSchemaVersion {
		return nil, "", invalidRequestFault(errors.New("Jellyfin credential schema is unsupported; reconnect the account"))
	}
	baseURL := strings.TrimSpace(attributes["base_url"])
	if baseURL == "" {
		baseURL = providerBaseURL(auth.GetProviderConfig())
	}
	userID := strings.TrimSpace(attributes["user_id"])
	if userID == "" {
		return nil, "", invalidRequestFault(errors.New("Jellyfin user binding is missing; reconnect the account"))
	}
	client, err := jellyfin.NewClient(baseURL, credentials.GetAccessToken(), s.httpClient)
	if err != nil {
		return nil, "", invalidRequestFault(err)
	}
	return client, userID, nil
}

func applyEvent(ctx context.Context, client *jellyfin.Client, event *pluginv1.WatchSyncEvent) (*pluginv1.WatchSyncApplyResult, *pluginv1.WatchSyncFault) {
	if event == nil || strings.TrimSpace(event.GetEventId()) == "" {
		return rejectedResult("", pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, "watch-sync event ID is required"), nil
	}

	played := false
	switch event.GetOperation() {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED:
		played = true
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_UNWATCHED:
		played = false
	default:
		return rejectedResult(event.GetEventId(), pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, "Jellyfin plugin supports only watched and unwatched operations"), nil
	}

	media := event.GetMedia()
	kind := ""
	if media != nil {
		switch media.GetMediaType() {
		case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE:
			kind = "Movie"
		case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
			kind = "Episode"
		}
	}
	if kind == "" {
		return rejectedResult(event.GetEventId(), pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, "movie or episode media identity is required"), nil
	}

	item, err := client.ResolveItem(ctx, jellyfin.MediaRef{
		Kind:        kind,
		Title:       media.GetTitle(),
		ExternalIDs: media.GetExternalIds(),
	})
	if err != nil {
		return resultFromError(event.GetEventId(), err)
	}
	if item.UserData.Played == played {
		return &pluginv1.WatchSyncApplyResult{
			EventId: event.GetEventId(),
			Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE,
		}, nil
	}
	if err := client.SetPlayed(ctx, item.ID, played); err != nil {
		return resultFromError(event.GetEventId(), err)
	}
	return &pluginv1.WatchSyncApplyResult{
		EventId: event.GetEventId(),
		Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED,
	}, nil
}

func resultFromError(eventID string, err error) (*pluginv1.WatchSyncApplyResult, *pluginv1.WatchSyncFault) {
	fault := faultFromError(err)
	switch fault.GetCode() {
	case pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
		pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED,
		pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED:
		return nil, fault
	case pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
		pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT:
		return &pluginv1.WatchSyncApplyResult{
			EventId: eventID,
			Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED,
			Fault:   fault,
		}, nil
	default:
		return &pluginv1.WatchSyncApplyResult{
			EventId: eventID,
			Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY,
			Fault:   fault,
		}, nil
	}
}

func rejectedResult(eventID string, code pluginv1.WatchSyncFaultCode, message string) *pluginv1.WatchSyncApplyResult {
	return &pluginv1.WatchSyncApplyResult{
		EventId: eventID,
		Status:  pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED,
		Fault:   &pluginv1.WatchSyncFault{Code: code, SafeMessage: message},
	}
}

func faultFromError(err error) *pluginv1.WatchSyncFault {
	fault := &pluginv1.WatchSyncFault{
		Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
		SafeMessage: "temporary Jellyfin request failure",
	}
	switch {
	case errors.Is(err, jellyfin.ErrNoStableIdentifier):
		fault.Code = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST
		fault.SafeMessage = err.Error()
	case errors.Is(err, jellyfin.ErrNotFound), errors.Is(err, jellyfin.ErrAmbiguous):
		fault.Code = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT
		fault.SafeMessage = err.Error()
	}

	var apiErr *jellyfin.APIError
	if !errors.As(err, &apiErr) {
		return fault
	}
	switch apiErr.Status {
	case http.StatusUnauthorized:
		fault.Code = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL
		fault.SafeMessage = "Jellyfin access token is invalid or revoked"
	case http.StatusForbidden:
		fault.Code = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED
		fault.SafeMessage = "Jellyfin denied access for this user"
	case http.StatusTooManyRequests:
		fault.Code = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED
		fault.SafeMessage = "Jellyfin rate limit reached"
		if apiErr.RetryAfter > 0 {
			fault.RetryAfter = durationpb.New(apiErr.RetryAfter)
		}
	default:
		if apiErr.Status >= 400 && apiErr.Status < 500 {
			fault.Code = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT
			fault.SafeMessage = "Jellyfin rejected the request"
		}
	}
	return fault
}

func invalidRequestFault(err error) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{
		Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
		SafeMessage: err.Error(),
	}
}

func unsupportedAuthFault() *pluginv1.WatchSyncFault {
	return invalidRequestFault(errors.New("Jellyfin provider supports API-key exchange only"))
}

func identityMismatchFault() *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{
		Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED,
		SafeMessage: "Jellyfin credential identity no longer matches this Silo profile connection",
	}
}

func providerBaseURL(config *pluginv1.WatchSyncProviderConfig) string {
	if config == nil {
		return ""
	}
	if baseURL := strings.TrimSpace(config.GetValues()["jellyfin.base_url"]); baseURL != "" {
		return baseURL
	}
	// Temporary compatibility with pre-#550 installation-wide configuration.
	return strings.TrimSpace(config.GetValues()["provider.base_url"])
}

func accountProto(user jellyfin.User) *pluginv1.WatchSyncAccount {
	return &pluginv1.WatchSyncAccount{
		ExternalSubject: user.ID,
		Username:        user.Name,
		DisplayName:     user.Name,
	}
}

func main() {
	manifest, err := loadManifest()
	if err != nil {
		panic(err)
	}
	srv := &server{manifest: manifest}
	sdkruntime.Serve(sdkruntime.ServeConfig{Servers: sdkruntime.CapabilityServers{
		Runtime:           srv,
		WatchSyncProvider: srv,
	}})
}

func loadManifest() (*pluginv1.PluginManifest, error) {
	manifest, err := publicmanifest.Load(manifestJSON)
	if err != nil {
		return nil, fmt.Errorf("load embedded manifest: %w", err)
	}
	if version != "" {
		manifest.Version = version
	}
	path, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read executable: %w", err)
	}
	checksum := sha256.Sum256(data)
	manifest.Checksum = hex.EncodeToString(checksum[:])
	return manifest, nil
}
