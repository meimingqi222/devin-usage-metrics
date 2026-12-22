package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/credentialid"
	"github.com/meimingqi222/devin-usage-metrics/internal/quota"
)

var (
	devinAuthorizationURL = "https://app.devin.ai/auth/windsurf/show-auth-code"
	devinExchangeURL      = "https://server.codeium.com/exa.seat_management_pb.SeatManagementService/ExchangeDevinCode"
	devinIdentityURL      = "https://server.codeium.com/exa.seat_management_pb.SeatManagementService/GetCurrentUserName"
	// Devin's authorization RPCs are answered for the desktop client
	// cockpit-tools presents, as they are for its own exchange flow.
	devinUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"
	devinHTTPClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
)

// DevinSignInURL opens Devin's official authorization-code page. A fresh state
// value is generated for each dialog, as in the official client flow.
func DevinSignInURL() string {
	values := url.Values{
		"prompt":   {"select_account"},
		"state":    {randomURL(16)},
		"intent":   {"windsurf"},
		"workflow": {""},
		"from":     {"redirect"},
	}
	return devinAuthorizationURL + "?" + values.Encode()
}

// ExchangeDevinCode exchanges the code shown by Devin for a session token and
// the account/org identity needed by the CLI. Response bodies are never
// included in errors because they may contain credentials.
func ExchangeDevinCode(ctx context.Context, code string) (map[string]any, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("Devin authorization code is empty")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	exchange, err := devinRPC(ctx, devinExchangeURL, map[string]any{"code": code}, "")
	if err != nil {
		return nil, err
	}
	session := firstString(exchange, "sessionToken", "session_token")
	if !strings.HasPrefix(session, "devin-session-token$") {
		return nil, errors.New("Devin returned an invalid session token")
	}
	name, email, err := devinSessionIdentity(ctx, session)
	if err != nil {
		return nil, err
	}
	doc := NormalizeDevinDocument(map[string]any{
		"windsurf_api_key": session,
		"session_token":    session,
		"account_id":       firstString(exchange, "accountId", "account_id"),
		"org_id":           firstString(exchange, "primaryOrgId", "primary_org_id", "orgId", "org_id"),
		"email":            email,
		"name":             name,
	})
	if !quota.DevinCLIAccount(doc) {
		return nil, errors.New("Devin authorization did not return an organization ID")
	}
	return doc, nil
}

// devinSessionIdentity asks Devin who a session token belongs to. The
// GetCurrentUser protobuf answers with the full display identity (field 3
// name, field 7 email) for a bare session token — verified against the live
// service — while the JSON GetCurrentUserName RPC only ever returns the
// username, never the email. The protobuf is therefore primary, the RPC the
// fallback.
func devinSessionIdentity(ctx context.Context, session string) (name, email string, err error) {
	if n, e, err := devinUserStatusIdentity(ctx, session); err == nil && (n != "" || e != "") {
		return n, e, nil
	}
	identity, err := devinRPC(ctx, devinIdentityURL, map[string]any{}, session)
	if err != nil {
		return "", "", err
	}
	name = firstString(identity, "name", "displayName", "display_name")
	email = firstString(identity, "email", "emailAddress", "email_address")
	if email == "" && strings.Contains(name, "@") {
		email = name
	}
	if name == "" && email == "" {
		return "", "", errors.New("Devin returned no account identity")
	}
	return name, email, nil
}

// devinUserStatusIdentity runs the one-step GetCurrentUser exchange a session
// token is entitled to: the same call the auth1 chain ends with, but needing
// nothing beyond the token itself.
func devinUserStatusIdentity(ctx context.Context, session string) (name, email string, err error) {
	body := auth1ProtoString(1, session)
	body = append(body, 0x10, 0x01, 0x20, 0x01)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", auth1URL(devinGetCurrentURL), bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("connect-protocol-version", "1")
	req.Header.Set("Accept", "application/proto")
	req.Header.Set("x-auth-token", session)
	req.Header.Set("x-devin-session-token", session)
	resp, err := devinHTTPClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("the Devin service answered HTTP %d", resp.StatusCode)
	}
	name, email = parseUserStatusIdentity(raw)
	if name == "" && email == "" {
		return "", "", errors.New("the Devin service returned no identity")
	}
	return name, email, nil
}

// ResolveDevinIdentities fills in the email of pasted session tokens Devin
// still names, so those accounts are listed under their email and can sync.
// It is a best effort: a token Devin rejects or cannot be asked about stays
// unnamed, and other token kinds are not asked about at all.
func ResolveDevinIdentities(ctx context.Context, docs []map[string]any) {
	for _, doc := range docs {
		token := quota.DevinAPIKey(doc)
		if credentialid.Of("devin", doc).Email != "" || !strings.HasPrefix(token, "devin-session-token$") || ctx.Err() != nil {
			continue
		}
		lookup, cancel := context.WithTimeout(ctx, 15*time.Second)
		name, email, err := devinSessionIdentity(lookup, token)
		cancel()
		if err != nil {
			continue
		}
		if email != "" {
			doc["email"] = email
		}
		if firstString(doc, "name") == "" {
			doc["name"] = name
		}
	}
}

// ParseDevinImport accepts a raw token, one normalized/cockpit-tools account
// object, an array, or an object with an accounts array. Raw tokens use org.
func ParseDevinImport(content, org string) ([]map[string]any, error) {
	if len(content) > 8<<20 {
		return nil, errors.New("Devin account import exceeds the 8 MiB limit")
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, errors.New("paste a Devin token or account JSON first")
	}
	if !strings.HasPrefix(content, "{") && !strings.HasPrefix(content, "[") {
		seed := map[string]any{"windsurf_api_key": content, "org_id": org}
		if strings.HasPrefix(content, "auth1_") {
			// auth1 is the desktop IDE's long-lived credential, not the CLI's
			// session token: the refresh chain mints the session token, so a
			// bare auth1 paste imports without an organization ID.
			seed = map[string]any{"auth1_token": content}
		}
		doc := NormalizeDevinDocument(seed)
		if !quota.DevinCLIAccount(doc) && str(doc["auth1_token"]) == "" {
			return nil, errors.New("a raw Devin token also requires its organization ID")
		}
		return []map[string]any{doc}, nil
	}
	var value any
	if err := json.Unmarshal([]byte(content), &value); err != nil {
		return nil, errors.New("Devin account JSON is invalid")
	}
	if object, ok := value.(map[string]any); ok {
		if list, ok := object["accounts"].([]any); ok {
			value = list
		}
	}
	var list []any
	switch v := value.(type) {
	case map[string]any:
		list = []any{v}
	case []any:
		list = v
	default:
		return nil, errors.New("Devin account JSON must be an object or array")
	}
	if len(list) == 0 || len(list) > 512 {
		return nil, errors.New("Devin import must contain between 1 and 512 accounts")
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		object, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("Devin import contains an invalid account")
		}
		doc := NormalizeDevinDocument(object)
		if !quota.DevinCLIAccount(doc) {
			return nil, errors.New("each Devin account needs an API/session token and organization ID")
		}
		out = append(out, doc)
	}
	return out, nil
}

// NormalizeDevinDocument converts cockpit-tools' WindsurfAccount export and
// this app's native format into one credential shape.
func NormalizeDevinDocument(doc map[string]any) map[string]any {
	out := make(map[string]any, len(doc)+4)
	for key, value := range doc {
		out[key] = value
	}
	if token := quota.DevinAPIKey(doc); token != "" {
		out["windsurf_api_key"] = token
	}
	if org := quota.DevinOrg(doc); org != "" {
		out["org_id"] = org
	}
	if account := firstString(doc, "account_id", "devin_account_id"); account != "" {
		out["account_id"] = account
	}
	if email := firstString(doc, "email", "github_email"); email != "" {
		out["email"] = email
	}
	if name := firstString(doc, "name", "github_name"); name != "" {
		out["name"] = name
	}
	if plan := firstString(doc, "plan", "copilot_plan"); plan != "" {
		out["plan"] = plan
	}
	if server := firstString(doc, "api_server_url", "windsurf_api_server_url"); server != "" {
		out["api_server_url"] = server
	}
	if session := firstString(doc, "session_token", "devin_session_token", "windsurf_auth_token"); session != "" {
		out["session_token"] = session
	}
	if auth1 := firstString(doc, "auth1_token", "devin_auth1_token"); auth1 != "" {
		out["auth1_token"] = auth1
	}
	return out
}

func firstString(doc map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := doc[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func devinRPC(ctx context.Context, endpoint string, body map[string]any, token string) (map[string]any, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, errors.New("could not encode Devin authorization request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, errors.New("could not create Devin authorization request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", devinUserAgent)
	if token != "" {
		req.Header.Set("X-Auth-Token", token)
	}
	resp, err := devinHTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not reach Devin authorization service")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, errors.New("could not read Devin authorization response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if endpoint == devinExchangeURL && (resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403) {
			return nil, errors.New("Devin rejected the authorization code; generate a new code and try again")
		}
		return nil, fmt.Errorf("Devin authorization service returned HTTP %d", resp.StatusCode)
	}
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil || result == nil {
		return nil, errors.New("Devin returned an invalid authorization response")
	}
	return result, nil
}
