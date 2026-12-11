package accounts

// Devin Auth (auth1) protocol client, ported from cockpit-tools'
// windsurf_devin_oauth.rs. The chain turns the long-lived auth1 credential
// into a fresh session token, account/org identity and a machine-bound
// ide_token. The desktop switch injects the refreshed session token as the
// local access credential — cockpit-tools' current behavior — and uses the
// ide_token only as proof that the chain completed.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Endpoint URLs are variables so tests can point the chain at a mock.
var (
	devinPasswordLoginURL = "https://windsurf.com/_devin-auth/password/login"
	devinPostAuthURL      = "https://windsurf.com/_backend/exa.seat_management_pb.SeatManagementService/WindsurfPostAuth"
	devinGetOTTURL        = "https://windsurf.com/_backend/exa.seat_management_pb.SeatManagementService/GetOneTimeAuthToken"
	devinRegisterUserURL  = "https://register.windsurf.com/exa.seat_management_pb.SeatManagementService/RegisterUser"
	devinGetCurrentURL    = "https://windsurf.com/_backend/exa.seat_management_pb.SeatManagementService/GetCurrentUser"
)

// devinAuth1Base overrides the windsurf.com endpoints in tests.
var devinAuth1Base = ""

// devinAuth1RetryDelay is the pause before the second auth1 attempt. Tests
// set it to zero (see TestMain) so failure-path tests do not each wait out
// the production 1.5s backoff.
var devinAuth1RetryDelay = 1500 * time.Millisecond

func auth1URL(endpoint string) string {
	if devinAuth1Base == "" {
		return endpoint
	}
	for _, host := range []string{"https://windsurf.com", "https://register.windsurf.com"} {
		if strings.HasPrefix(endpoint, host) {
			return devinAuth1Base + strings.TrimPrefix(endpoint, host)
		}
	}
	return endpoint
}

// DevinIDERefresh is everything a desktop injection needs.
type DevinIDERefresh struct {
	IDEToken      string
	SessionToken  string
	Auth1Token    string
	AccountID     string
	OrgID         string
	UserStatusB64 string // UserStatus protobuf, base64; empty when GetCurrentUser failed
	Name          string // parsed out of the UserStatus protobuf (user message, fields 2/3)
	Email         string
}

// parseUserStatusIdentity reads the display name and email out of the
// UserStatus protobuf using the layout measured against the live service.
// Everything else in the message is plan state, which the quota path reads
// separately.
func parseUserStatusIdentity(raw []byte) (name, email string) {
	// Measured against the live service (2026-12): the response wraps the
	// user message in field 1, and inside it field 2 is the display name,
	// field 3 the email (field 9 repeats it). cockpit-tools parses fields
	// 3/7 of the outer message, which does not match what the service
	// actually sends — outer field 7 is a team descriptor whose embedded
	// text can contain an email lookalike.
	user := auth1ProtoMessage(raw, 1)
	if user == nil {
		return "", ""
	}
	name = auth1ProtoField(user, 2)
	email = auth1ProtoField(user, 3)
	if email == "" {
		email = auth1ProtoField(user, 9)
	}
	if !devinEmailPlausible(email) {
		email = ""
	}
	if !devinNamePlausible(name) {
		name = ""
	}
	return name, email
}

// devinEmailPlausible rejects the corruption a wrong field read produces:
// synthetic key material carries $ and whitespace, real emails carry neither.
func devinEmailPlausible(email string) bool {
	if !strings.Contains(email, "@") {
		return false
	}
	for _, r := range email {
		if r == '$' || r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return false
		}
	}
	return true
}

// devinNamePlausible rejects mojibake and control bytes: a name is printable
// text, never raw proto fragments.
func devinNamePlausible(name string) bool {
	if name == "" {
		return true
	}
	for _, r := range name {
		if r < 0x20 {
			return false
		}
	}
	return !strings.Contains(name, "$")
}

// auth1ProtoMessage returns the length-delimited payload of the field, the
// nested-message counterpart of auth1ProtoField.
func auth1ProtoMessage(data []byte, target uint64) []byte {
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 {
			return nil
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			_, n := binary.Uvarint(data)
			if n <= 0 {
				return nil
			}
			data = data[n:]
		case 2:
			l, n := binary.Uvarint(data)
			if n <= 0 || l > uint64(len(data)-n) {
				return nil
			}
			data = data[n:]
			if tag>>3 == target {
				return data[:int(l)]
			}
			data = data[int(l):]
		case 1:
			if len(data) < 8 {
				return nil
			}
			data = data[8:]
		case 5:
			if len(data) < 4 {
				return nil
			}
			data = data[4:]
		default:
			return nil
		}
	}
	return nil
}

func auth1ProtoString(field uint64, s string) []byte {
	out := binary.AppendUvarint(nil, field<<3|2)
	out = binary.AppendUvarint(out, uint64(len(s)))
	return append(out, s...)
}

// auth1ProtoField returns the first length-delimited string for the field.
func auth1ProtoField(data []byte, target uint64) string {
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 {
			return ""
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			_, n := binary.Uvarint(data)
			if n <= 0 {
				return ""
			}
			data = data[n:]
		case 2:
			l, n := binary.Uvarint(data)
			if n <= 0 || l > uint64(len(data)-n) {
				return ""
			}
			data = data[n:]
			if tag>>3 == target {
				return string(data[:int(l)])
			}
			data = data[int(l):]
		case 1:
			if len(data) < 8 {
				return ""
			}
			data = data[8:]
		case 5:
			if len(data) < 4 {
				return ""
			}
			data = data[4:]
		default:
			return ""
		}
	}
	return ""
}

func auth1Post(ctx context.Context, url string, body []byte, headers map[string]string) ([]byte, error) {
	var lastErr error
	for attempt := range 2 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * devinAuth1RetryDelay):
			}
		}
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/proto")
		req.Header.Set("connect-protocol-version", "1")
		req.Header.Set("Accept", "application/proto")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := devinHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("the Devin service answered HTTP %d", resp.StatusCode)
			continue
		}
		return raw, nil
	}
	return nil, lastErr
}

func devinIdentityHeaders(session, auth1, account, org string) map[string]string {
	h := map[string]string{
		"Origin":  "https://windsurf.com",
		"Referer": "https://windsurf.com/editor/auth-success",
	}
	if session != "" {
		h["x-auth-token"] = session
		h["x-devin-session-token"] = session
	}
	if account != "" {
		h["x-devin-account-id"] = account
	}
	if org != "" {
		h["x-devin-primary-org-id"] = org
	}
	if auth1 != "" {
		h["x-devin-auth1-token"] = auth1
	}
	return h
}

// RefreshDevinIDE runs PostAuth → GetOneTimeAuthToken → RegisterUser →
// GetCurrentUser and returns everything a desktop injection needs. Any step
// but the last failing is fatal: a partial result injects a login that can
// sign in but not message.
func RefreshDevinIDE(ctx context.Context, auth1Token string) (DevinIDERefresh, error) {
	auth1 := strings.TrimSpace(auth1Token)
	if !strings.HasPrefix(auth1, "auth1_") {
		return DevinIDERefresh{}, errors.New("the credential is not an auth1 token")
	}
	// Step 1: auth1 → session token + account + org.
	h := devinIdentityHeaders("", auth1, "", "")
	h["Referer"] = "https://windsurf.com/account/login"
	raw, err := auth1Post(ctx, auth1URL(devinPostAuthURL), auth1ProtoString(1, auth1), h)
	if err != nil {
		return DevinIDERefresh{}, fmt.Errorf("Devin sign-in exchange failed: %w", err)
	}
	session := auth1ProtoField(raw, 1)
	if !strings.HasPrefix(session, "devin-session-token$") {
		return DevinIDERefresh{}, errors.New("the Devin service returned no session token")
	}
	auth1Back := auth1ProtoField(raw, 3)
	if auth1Back == "" {
		auth1Back = auth1
	}
	accountID := auth1ProtoField(raw, 4)
	orgID := auth1ProtoField(raw, 5)
	if accountID == "" || orgID == "" {
		return DevinIDERefresh{}, errors.New("the Devin service returned no account identity")
	}

	// Step 2: session → one-time token.
	raw, err = auth1Post(ctx, auth1URL(devinGetOTTURL), auth1ProtoString(1, session), devinIdentityHeaders(session, auth1Back, accountID, orgID))
	if err != nil {
		return DevinIDERefresh{}, fmt.Errorf("Devin one-time-token exchange failed: %w", err)
	}
	ott := auth1ProtoField(raw, 1)
	if !strings.HasPrefix(ott, "ott$") {
		return DevinIDERefresh{}, errors.New("the Devin service returned no one-time token")
	}

	// Step 3: one-time token → machine-bound IDE token. RegisterUser binds
	// the token to the connect-go user agent the IDE itself uses; the header
	// must match exactly or messaging is denied.
	headers := map[string]string{"User-Agent": "connect-go/1.18.1 (go1.26.1)"}
	raw, err = auth1Post(ctx, auth1URL(devinRegisterUserURL), auth1ProtoString(1, ott), headers)
	if err != nil {
		return DevinIDERefresh{}, fmt.Errorf("Devin IDE registration failed: %w", err)
	}
	ideToken := scanSessionToken(raw)
	if ideToken == "" {
		return DevinIDERefresh{}, errors.New("the Devin service returned no IDE token")
	}

	// Step 4: the UserStatus protobuf the IDE shows in its account UI. Its
	// absence degrades the display but never the login, so it is best effort.
	out := DevinIDERefresh{
		IDEToken:     ideToken,
		SessionToken: session,
		Auth1Token:   auth1Back,
		AccountID:    accountID,
		OrgID:        orgID,
	}
	// The IDE's own flow asks with the session token, not the machine-bound
	// ide_token (verified against cockpit-tools' working client); the
	// ide_token can be scoped to messaging only.
	body := auth1ProtoString(1, session)
	body = append(body, 0x10, 0x01, 0x20, 0x01)
	h = devinIdentityHeaders(session, auth1Back, accountID, orgID)
	h["Referer"] = "https://windsurf.com/"
	if raw, err := auth1Post(ctx, auth1URL(devinGetCurrentURL), body, h); err == nil && len(raw) > 0 {
		out.UserStatusB64 = base64.StdEncoding.EncodeToString(raw)
		out.Name, out.Email = parseUserStatusIdentity(raw)
	}
	return out, nil
}

// scanSessionToken finds the first devin-session-token$ ASCII string.
func scanSessionToken(raw []byte) string {
	const needle = "devin-session-token$"
	idx := bytes.Index(raw, []byte(needle))
	if idx < 0 {
		return ""
	}
	end := idx
	for end < len(raw) && raw[end] >= 0x20 && raw[end] < 0x7f {
		end++
	}
	return string(raw[idx:end])
}

// LoginDevinPassword exchanges email+password for the long-lived auth1
// credential at the IDE's own login endpoint.
func LoginDevinPassword(ctx context.Context, email, password string) (string, error) {
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return "", errors.New("email and password are required")
	}
	payload, err := json.Marshal(map[string]string{
		"email": email, "password": password, "product": "Windsurf",
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", auth1URL(devinPasswordLoginURL), bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Origin", "https://windsurf.com")
	req.Header.Set("Referer", "https://windsurf.com/account/login")
	req.Header.Set("User-Agent", devinUserAgent)
	resp, err := devinHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return "", errors.New("wrong email or password")
	}
	if resp.StatusCode == 404 {
		return "", errors.New("this email is not registered with Devin")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("the Devin login service answered HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", errors.New("the Devin login response is not JSON")
	}
	if !strings.HasPrefix(parsed.Token, "auth1_") {
		return "", errors.New("the Devin login response carried no credential")
	}
	return parsed.Token, nil
}

// EnrichDevinAuth1 expands documents that carry only the long-lived auth1
// credential: the refresh chain mints the CLI session token, organization
// and account identity, and the IDE display protobuf. Documents already
// holding a session token are left alone. Failures are per-document best
// effort — the error return reports the first one.
func EnrichDevinAuth1(ctx context.Context, docs []map[string]any) error {
	var firstErr error
	for _, doc := range docs {
		if str(doc["auth1_token"]) == "" || quotaDevinCLIReady(doc) {
			continue
		}
		docCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		refresh, err := devinRefresh(docCtx, str(doc["auth1_token"]))
		cancel()
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("the auth1 credential could not be refreshed: %w", err)
			}
			continue
		}
		if doc["windsurf_api_key"] == nil || str(doc["windsurf_api_key"]) == "" {
			doc["windsurf_api_key"] = refresh.SessionToken
		}
		if str(doc["org_id"]) == "" {
			doc["org_id"] = refresh.OrgID
		}
		if str(doc["account_id"]) == "" {
			doc["account_id"] = refresh.AccountID
		}
		if refresh.UserStatusB64 != "" && str(doc["devin_user_status_proto_b64"]) == "" {
			doc["devin_user_status_proto_b64"] = refresh.UserStatusB64
		}
		// The UserStatus protobuf carries the display identity directly;
		// the separate GetCurrentUserName RPC is the fallback for chains
		// whose GetCurrentUser step failed.
		if refresh.Email != "" && str(doc["email"]) == "" {
			doc["email"] = refresh.Email
		}
		if refresh.Name != "" && str(doc["name"]) == "" {
			doc["name"] = refresh.Name
		}
		if str(doc["email"]) == "" && refresh.SessionToken != "" {
			name, email, err := devinSessionIdentity(ctx, refresh.SessionToken)
			if err == nil {
				if str(doc["name"]) == "" {
					doc["name"] = name
				}
				doc["email"] = email
			}
		}
	}
	return firstErr
}

func quotaDevinCLIReady(doc map[string]any) bool {
	return str(doc["windsurf_api_key"]) != "" && str(doc["org_id"]) != ""
}
