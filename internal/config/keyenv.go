// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	EnvSandbox    = "sandbox"
	EnvProduction = "production"
)

var (
	// ErrInvalidEnvironment reports an environment name other than sandbox or production.
	ErrInvalidEnvironment = errors.New("invalid Straddle environment")
	// ErrEnvironmentMismatch reports a key whose JWT environment claim does not match the target environment.
	ErrEnvironmentMismatch = errors.New("API key environment mismatch")
)

// ValidEnvironment reports whether env is one of the two supported Straddle environments.
func ValidEnvironment(env string) bool {
	return env == EnvSandbox || env == EnvProduction
}

// ValidateEnvironment trims raw and rejects values other than sandbox or production.
func ValidateEnvironment(raw string) (string, error) {
	env := strings.TrimSpace(raw)
	if !ValidEnvironment(env) {
		return "", fmt.Errorf("%w %q: must be %s or %s", ErrInvalidEnvironment, env, EnvSandbox, EnvProduction)
	}
	return env, nil
}

// KeyEnvironment decodes the unverified JWT payload of token and returns its
// environment claim when it is "sandbox" or "production". Signature verification
// remains the API server's job; this local check only guards against sending or
// saving a key in the wrong environment.
func KeyEnvironment(token string) (string, bool) {
	raw := strings.TrimSpace(token)
	if raw == "" {
		return "", false
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", false
	}
	payloadPart := strings.TrimRight(parts[1], "=")
	payload, err := base64.RawURLEncoding.DecodeString(payloadPart)
	if err != nil {
		return "", false
	}
	var claims struct {
		Environment string `json:"environment"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", false
	}
	env := strings.ToLower(strings.TrimSpace(claims.Environment))
	if !ValidEnvironment(env) {
		return "", false
	}
	return env, true
}

// ValidateKeyEnvironment rejects token when its JWT environment claim names a
// different environment than expectedEnv. Keys without a decodable claim pass
// through for server verification. Never includes key material in errors.
func ValidateKeyEnvironment(expectedEnv, token string) error {
	claim, ok := KeyEnvironment(token)
	if !ok || claim == expectedEnv {
		return nil
	}
	return fmt.Errorf("%w: key belongs to %s, not %s\nhint: pass --env %s or use a %s key",
		ErrEnvironmentMismatch, claim, expectedEnv, claim, expectedEnv)
}

func bearerTokenFromHeader(header string) string {
	fields := strings.Fields(strings.TrimSpace(header))
	if len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") {
		return fields[1]
	}
	return ""
}
