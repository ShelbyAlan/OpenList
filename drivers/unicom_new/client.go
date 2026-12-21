package unicomnew

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	unicomBaseURL      = "https://panservice.mail.wo.cn"
	unicomDispatcher   = unicomBaseURL + "/wohome/dispatcher"
	unicomLoginURL     = "https://loginxhm.10010.com/mobileService/onLine.htm"
	unicomTicketURL    = "https://m.client.10010.com/edop_ng/getTicketByNative"
	unicomTicketAppID  = "edop_unicom_d67b3e30"
	unicomClientID     = "1001000003"
	unicomChannel      = "wohome"
	unicomAESIV        = "wNSOYIB1k1DjY5lA"
	unicomLoginVersion = "iphone_c@12.1000"
	// Legacy fixed deviceId used by the onLine.htm login endpoint. The server
	// has bound this value; changing it makes the token login fail.
	unicomLegacyDeviceID = "e1c8408b3e549140ea149bae9d49ed4f922cbfbf21fd77551edfd10b7293532e"
	// Default appId used when the account is configured as a bare token.
	unicomDefaultAppID = "5f3af42ad4912d306b5053abf90c7ebbb695887bc870ae0706d573c348539c26c5c0a878641fcc0d3e90acb9be1e6ef858a59af546f3c826988332376b7d18c8ea2398ee3a9c3db947e2471d32a49612"

	unicomLoginUA  = "ChinaUnicom4.x/12.10 (com.chinaunicom.mobilebusiness; build:56; iOS 26.3.0) Alamofire/4.7.3 unicom{version:iphone_c@12.1000}"
	unicomTicketUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 16_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 unicom{version:iphone_c@12.0301}"
	unicomWebUA    = "Mozilla/5.0 (Linux; Android 17; 2602BRT18C Build/CP2A.260605.016; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/159.0.8154.107 Mobile Safari/537.36; unicom{version:android@13.0300,desmobile:0};devicetype{deviceBrand:Xiaomi,deviceModel:2602BRT18C};OSVersion/17;ltst;"

	dispatcherHeaderKey = "HandheldHallAutoLoginV2"
)

const (
	bodySecret = "secret" // {"param": enc, "clientId": ..., "secret": true}
	bodyKey    = "key"    // {"param": enc, "key": true}
	bodyPlain  = "plain"  // body is sent as-is
)

type apiError struct {
	Key  string
	Code string
	Desc string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("unicom %s failed: [%s] %s", e.Key, e.Code, e.Desc)
}

type requestHeader struct {
	Key     string `json:"key"`
	ResTime int64  `json:"resTime"`
	ReqSeq  int    `json:"reqSeq"`
	Channel string `json:"channel"`
	Sign    string `json:"sign"`
	Version string `json:"version"`
}

type requestEnvelope struct {
	Header requestHeader `json:"header"`
	Body   any           `json:"body"`
}

type responseEnvelope struct {
	Status string `json:"STATUS"`
	Msg    string `json:"MSG"`
	LogID  string `json:"LOGID"`
	Rsp    struct {
		RspCode string          `json:"RSP_CODE"`
		RspDesc string          `json:"RSP_DESC"`
		Data    json.RawMessage `json:"DATA"`
	} `json:"RSP"`
}

func parseAccount(account string) (tokenOnline, appID string) {
	account = strings.TrimSpace(account)
	if i := strings.LastIndex(account, "#"); i >= 0 {
		t := strings.TrimSpace(account[:i])
		a := strings.TrimSpace(account[i+1:])
		if a == "" {
			a = unicomDefaultAppID
		}
		return t, a
	}
	return account, unicomDefaultAppID
}

// login performs the China Unicom App token login and returns ecs_token.
func (d *NewUnicom) login(ctx context.Context) (string, error) {
	tokenOnline, appID := parseAccount(d.Token)
	if tokenOnline == "" {
		return "", errors.New("unicom account token is empty")
	}
	form := url.Values{}
	form.Set("reqtime", time.Now().Format("2006-01-02 15:04:05"))
	form.Set("version", unicomLoginVersion)
	form.Set("token_online", tokenOnline)
	form.Set("appId", appID)
	form.Set("step", "welcom")
	form.Set("isFirstInstall", "0")
	form.Set("deviceId", unicomLegacyDeviceID)

	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, unicomLoginURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", unicomLoginUA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("unicom app login request: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read unicom login response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unicom app login http %d: %s", res.StatusCode, snippet(body))
	}
	var lr loginResp
	if err := json.Unmarshal(body, &lr); err != nil {
		return "", fmt.Errorf("decode unicom login response: %w (%s)", err, snippet(body))
	}
	if code := rawString(lr.Code); code != "0" {
		msg := firstNonEmpty(lr.Desc, lr.Dsc, lr.Msg, "login failed")
		return "", fmt.Errorf("unicom app login error [%s]: %s", code, msg)
	}
	if lr.EcsToken == "" {
		return "", errors.New("unicom app login succeeded but ecs_token is empty")
	}
	return lr.EcsToken, nil
}

// getTicket exchanges ecs_token for a native ticket.
func (d *NewUnicom) getTicket(ctx context.Context, ecsToken string) (string, error) {
	u, err := url.Parse(unicomTicketURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("appId", unicomTicketAppID)
	q.Set("token", ecsToken)
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", unicomTicketUA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Connection", "keep-alive")

	res, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("unicom getTicketByNative request: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read ticket response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unicom getTicketByNative http %d: %s", res.StatusCode, snippet(body))
	}
	var tr ticketResp
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("decode ticket response: %w (%s)", err, snippet(body))
	}
	if tr.Ticket == "" {
		return "", fmt.Errorf("unicom getTicketByNative failed: code=%s(%v) desc=%s msg=%s", tr.RspCode, tr.Code, tr.RspDesc, tr.Msg)
	}
	return tr.Ticket, nil
}

// cloudLogin exchanges the native ticket for the cloud drive access token.
// This endpoint uses a plain (unencrypted) body and no accesstoken header.
func (d *NewUnicom) cloudLogin(ctx context.Context, ticket string) (string, error) {
	env, body, err := d.dispatch(ctx, "", dispatcherHeaderKey, map[string]any{
		"clientId": unicomClientID,
		"ticket":   ticket,
	}, bodyPlain)
	if err != nil {
		return "", err
	}
	if env.Rsp.RspCode != "0000" {
		return "", &apiError{Key: dispatcherHeaderKey, Code: env.Rsp.RspCode, Desc: env.Rsp.RspDesc}
	}
	var cl cloudLoginResp
	if err := json.Unmarshal(body, &cl); err != nil {
		return "", fmt.Errorf("decode cloud login response: %w (%s)", err, snippet(body))
	}
	if cl.Token == "" {
		return "", fmt.Errorf("unicom cloud login returned an empty token: %s", snippet(body))
	}
	return cl.Token, nil
}

// loginLocked refreshes the session while d.authMu is held.
func (d *NewUnicom) loginLocked(ctx context.Context) (string, error) {
	ecs, err := d.login(ctx)
	if err != nil {
		return "", err
	}
	ticket, err := d.getTicket(ctx, ecs)
	if err != nil {
		return "", err
	}
	token, err := d.cloudLogin(ctx, ticket)
	if err != nil {
		return "", err
	}
	d.cloudToken = token
	return token, nil
}

func (d *NewUnicom) ensureToken(ctx context.Context) (string, error) {
	d.authMu.RLock()
	token := d.cloudToken
	d.authMu.RUnlock()
	if token != "" {
		return token, nil
	}
	d.authMu.Lock()
	defer d.authMu.Unlock()
	if d.cloudToken != "" {
		return d.cloudToken, nil
	}
	return d.loginLocked(ctx)
}

// forceRefresh re-logs in when the token used by a failed request is still current.
func (d *NewUnicom) forceRefresh(ctx context.Context, failedToken string) (string, error) {
	d.authMu.Lock()
	defer d.authMu.Unlock()
	if d.cloudToken != "" && d.cloudToken != failedToken {
		return d.cloudToken, nil
	}
	d.cloudToken = ""
	return d.loginLocked(ctx)
}

func isAuthFailure(code, desc string) bool {
	if code == "1001" || code == "1002" || code == "401" {
		return true
	}
	lower := strings.ToLower(desc)
	return strings.Contains(lower, "token失效") || strings.Contains(lower, "token已失效") || strings.Contains(lower, "token invalid")
}

// call invokes an encrypted wohome dispatcher method with the normal
// {"param", "clientId", "secret":true} body and returns the decoded DATA.
func (d *NewUnicom) call(ctx context.Context, key string, param any) (json.RawMessage, error) {
	return d.callWithMode(ctx, key, param, bodySecret)
}

// callKeyMode invokes a wohome dispatcher method whose body is
// {"param": enc, "key": true} (GetZoneInfo, ClassifyRule, ...).
func (d *NewUnicom) callKeyMode(ctx context.Context, key string, param any) (json.RawMessage, error) {
	return d.callWithMode(ctx, key, param, bodyKey)
}

func (d *NewUnicom) callWithMode(ctx context.Context, key string, param any, mode string) (json.RawMessage, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		token, err := d.ensureToken(ctx)
		if err != nil {
			return nil, err
		}
		env, raw, err := d.dispatch(ctx, token, key, param, mode)
		if err != nil {
			return nil, err
		}
		if env.Rsp.RspCode == "0000" {
			data, err := d.decodeData(raw, token, key)
			if err != nil {
				return nil, err
			}
			return data, nil
		}
		code := env.Rsp.RspCode
		desc := env.Rsp.RspDesc
		if code == "" {
			code = env.Status
		}
		if desc == "" {
			desc = env.Msg
		}
		apiErr := &apiError{Key: key, Code: code, Desc: desc}
		lastErr = apiErr
		if attempt == 0 && isAuthFailure(code, desc) {
			if _, rerr := d.forceRefresh(ctx, token); rerr != nil {
				return nil, fmt.Errorf("%w (session refresh failed: %v)", apiErr, rerr)
			}
			continue
		}
		return nil, apiErr
	}
	return nil, lastErr
}

// dispatch signs, encrypts (unless bodyPlain) and sends one dispatcher call.
// For encrypted modes it returns the raw (still encrypted) DATA JSON.
func (d *NewUnicom) dispatch(ctx context.Context, token, key string, param any, mode string) (*responseEnvelope, json.RawMessage, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()

	header := newRequestHeader(key)
	var body any
	switch mode {
	case bodyPlain:
		body = param
	default:
		paramBytes, err := json.Marshal(param)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal %s param: %w", key, err)
		}
		enc, err := aesEncryptString(string(paramBytes), token)
		if err != nil {
			return nil, nil, fmt.Errorf("encrypt %s param: %w", key, err)
		}
		if mode == bodyKey {
			body = map[string]any{"param": enc, "key": true}
		} else {
			body = map[string]any{"param": enc, "clientId": unicomClientID, "secret": true}
		}
	}
	payload, err := json.Marshal(requestEnvelope{Header: header, Body: body})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, unicomDispatcher, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", unicomWebUA)
	req.Header.Set("X-Requested-With", "com.sinovatech.unicom.ui")
	if token != "" {
		req.Header.Set("accesstoken", token)
	}

	res, err := d.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("unicom %s request: %w", key, err)
	}
	defer res.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s response: %w", key, err)
	}
	if res.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("unicom %s http %d: %s", key, res.StatusCode, snippet(respBody))
	}
	var env responseEnvelope
	if err := json.Unmarshal(respBody, &env); err != nil {
		return nil, nil, fmt.Errorf("decode %s response: %w (%s)", key, err, snippet(respBody))
	}
	if env.Status != "" && env.Status != "200" {
		return &env, nil, nil
	}
	return &env, env.Rsp.Data, nil
}

func newRequestHeader(key string) requestHeader {
	resTime := time.Now().UnixMilli()
	reqSeq := rand.Intn(90000) + 100000
	version := ""
	sum := md5.Sum([]byte(fmt.Sprintf("%s%d%d%s%s", key, resTime, reqSeq, unicomChannel, version)))
	return requestHeader{
		Key:     key,
		ResTime: resTime,
		ReqSeq:  reqSeq,
		Channel: unicomChannel,
		Sign:    hex.EncodeToString(sum[:]),
		Version: version,
	}
}

// decodeData decrypts a DATA JSON string with the access token and returns
// the plaintext JSON; plain object DATA is returned as-is.
func (d *NewUnicom) decodeData(raw json.RawMessage, token, key string) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage("null"), nil
	}
	if trimmed[0] != '"' {
		return trimmed, nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return nil, fmt.Errorf("decode %s DATA string: %w", key, err)
	}
	if s == "" {
		return json.RawMessage("null"), nil
	}
	plain, err := aesDecryptString(s, token)
	if err != nil {
		if json.Valid([]byte(s)) {
			return json.RawMessage(s), nil
		}
		return nil, fmt.Errorf("decrypt %s DATA: %w", key, err)
	}
	plain = bytes.TrimSpace(plain)
	if len(plain) == 0 {
		return json.RawMessage("null"), nil
	}
	return json.RawMessage(plain), nil
}

func aesEncryptString(plain, token string) (string, error) {
	key, err := tokenKey(token)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	data := pkcs7Pad([]byte(plain), aes.BlockSize)
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(block, []byte(unicomAESIV)).CryptBlocks(out, data)
	return base64.StdEncoding.EncodeToString(out), nil
}

func aesDecryptString(encoded, token string) ([]byte, error) {
	key, err := tokenKey(token)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("invalid ciphertext length %d", len(raw))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, []byte(unicomAESIV)).CryptBlocks(out, raw)
	return pkcs7Unpad(out, aes.BlockSize)
}

func tokenKey(token string) ([]byte, error) {
	if len(token) < 16 {
		return nil, fmt.Errorf("access token too short (%d < 16)", len(token))
	}
	return []byte(token[:16]), nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padded data length")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, errors.New("invalid pkcs7 padding")
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, errors.New("invalid pkcs7 padding")
		}
	}
	return data[:len(data)-pad], nil
}

// fetchUsage calls QueryCloudUsageInfo and returns parsed quota info.
func (d *NewUnicom) fetchUsage(ctx context.Context) (*usageResp, error) {
	raw, err := d.call(ctx, "QueryCloudUsageInfo", map[string]any{"clientId": unicomClientID})
	if err != nil {
		return nil, err
	}
	var u usageResp
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil, fmt.Errorf("decode usage info: %w (%s)", err, snippet(raw))
	}
	if u.VipLevel != "" {
		d.metaMu.Lock()
		d.vipLevel = u.VipLevel
		d.metaMu.Unlock()
	}
	return &u, nil
}

func (d *NewUnicom) currentVipLevel() string {
	d.metaMu.Lock()
	defer d.metaMu.Unlock()
	if d.vipLevel == "" {
		return "0"
	}
	return d.vipLevel
}

func rawString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if unq, err := strconv.Unquote(s); err == nil {
			return unq
		}
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func snippet(b []byte) string {
	const max = 300
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}
