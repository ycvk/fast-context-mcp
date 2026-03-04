package search

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var jwtCache sync.Map

type jwtEntry struct {
	Token     string
	ExpiresAt int64
}

func getCachedJWT(ctx context.Context, apiKey string, protocol protocolConfig) (string, error) {
	cacheKey := apiKey + "|" + protocol.AppVersion + "|" + protocol.LSVersion
	now := time.Now().Unix()
	if val, ok := jwtCache.Load(cacheKey); ok {
		entry := val.(jwtEntry)
		if entry.ExpiresAt > now+60 {
			return entry.Token, nil
		}
	}
	token, err := fetchJWT(ctx, apiKey, protocol)
	if err != nil {
		return "", err
	}
	exp := jwtExp(token)
	if exp == 0 {
		exp = now + 3600
	}
	jwtCache.Store(cacheKey, jwtEntry{Token: token, ExpiresAt: exp})
	return token, nil
}

func fetchJWT(ctx context.Context, apiKey string, protocol protocolConfig) (string, error) {
	meta := &ProtobufEncoder{}
	meta.WriteString(1, wsApp)
	meta.WriteString(2, protocol.AppVersion)
	meta.WriteString(3, apiKey)
	meta.WriteString(4, protocol.Locale)
	meta.WriteString(7, protocol.LSVersion)
	meta.WriteString(12, wsApp)
	meta.WriteBytes(30, []byte{0x00, 0x01})

	outer := &ProtobufEncoder{}
	outer.WriteMessage(1, meta)

	resp, err := unaryRequest(ctx, authBase+"/GetUserJwt", outer.Bytes(), false)
	if err != nil {
		return "", fmt.Errorf("GetUserJwt failed: %w", err)
	}
	for _, s := range extractStrings(resp) {
		if strings.HasPrefix(s, "eyJ") && strings.Contains(s, ".") {
			return s, nil
		}
	}
	return "", fmt.Errorf("failed to extract JWT from GetUserJwt response")
}

func checkRateLimit(ctx context.Context, apiKey, jwt string, protocol protocolConfig) (bool, error) {
	req := &ProtobufEncoder{}
	req.WriteMessage(1, buildMetadata(apiKey, jwt, protocol))
	req.WriteString(3, protocol.Model)
	_, err := unaryRequest(ctx, apiBase+"/CheckUserMessageRateLimit", req.Bytes(), true)
	if err == nil {
		return true, nil
	}
	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) && statusErr.Status == 429 {
		return false, nil
	}
	// Keep behavior consistent with Node: do not block on transient network issues.
	return true, fmt.Errorf("CheckUserMessageRateLimit failed: %w", err)
}

func jwtExp(jwt string) int64 {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return 0
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return 0
	}
	exp, ok := payload["exp"].(float64)
	if !ok {
		return 0
	}
	return int64(exp)
}
