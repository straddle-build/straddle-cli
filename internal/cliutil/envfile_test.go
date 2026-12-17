// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cliutil

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteEnvSecret(t *testing.T) {
	const key = "STRADDLE_WEBHOOK_SECRET"
	for _, tc := range []struct {
		name, before, after string
		force, exists       bool
	}{
		{"create", "", key + "=new\n", false, false},
		{"append", "# comment\nOTHER=foo", "# comment\nOTHER=foo\n" + key + "=new\n", false, false},
		{"empty", key + "=\n", key + "=new\n", false, false},
		{"refuse", key + "=old\n", key + "=old\n", false, true},
		{"duplicate", key + "=\nexport " + key + " = old\n", key + "=\nexport " + key + " = old\n", false, true},
		{"replace", "# keep\r\nexport " + key + " = old # local\r\nOTHER=x", "# keep\r\nexport " + key + " = new # local\r\nOTHER=x", true, false},
		{"empty with comment", key + "= # local\n", key + "=new # local\n", false, false},
		{"force empty with comment", key + "= # local\n", key + "=new # local\n", true, false},
		{"empty with comment and CRLF", "export " + key + " = # local\r\nOTHER=x", "export " + key + " =new # local\r\nOTHER=x", false, false},
		{"empty with unspaced comment", key + "=#local\n", key + "=new #local\n", false, false},
		{"refuse with comment", key + "=old # local\n", key + "=old # local\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".env")
			if tc.before != "" {
				if err := os.WriteFile(path, []byte(tc.before), 0644); err != nil {
					t.Fatal(err)
				}
			}
			err := WriteEnvSecret(path, key, "new", tc.force)
			if tc.exists {
				if !errors.Is(err, ErrEnvKeyExists) || strings.Contains(err.Error(), "old") || strings.Contains(err.Error(), "new") {
					t.Fatalf("unsafe conflict: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.after {
				t.Fatalf("got %q, %v; want %q", got, err, tc.after)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.exists && runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Fatalf("mode %v", info.Mode())
			}
		})
	}
}

func TestWriteEnvSecretRejectsUnsafeInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	for _, bad := range []string{"\n", "\r", "\x00", " ", "$", "`"} {
		if err := WriteEnvSecret(path, "KEY", "private"+bad+"other", true); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("value %q: %v", bad, err)
		}
	}
	for _, key := range []string{"", "0BAD", "A=B", "KEY\nOTHER"} {
		if err := WriteEnvSecret(path, key, "value", true); err == nil {
			t.Fatalf("accepted %q", key)
		}
	}
	if err := WriteEnvSecret(dir, "KEY", "value", true); err == nil {
		t.Fatal("accepted directory")
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skip(err)
	}
	if err := WriteEnvSecret(path, "KEY", "value", true); err == nil {
		t.Fatal("accepted symlink")
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatal("symlink replaced")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "original" {
		t.Fatal("target modified")
	}
}

func TestGenerateWebhookSecret(t *testing.T) {
	a, b := GenerateWebhookSecret(), GenerateWebhookSecret()
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(a, "whsec_"))
	if a == b || !strings.HasPrefix(a, "whsec_") || err != nil || len(decoded) != 32 {
		t.Fatal("expected fresh 256-bit Standard Webhooks secrets")
	}
}

func TestWriteEnvSecretConcurrentWriters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix file locking")
	}
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("OTHER=x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan string)
	const writers = 12
	for range writers {
		go func() {
			value := GenerateWebhookSecret()
			<-start
			if err := WriteEnvSecret(path, "KEY", value, false); err != nil {
				value = ""
			}
			results <- value
		}()
	}
	close(start)
	var winner string
	for range writers {
		if value := <-results; value != "" {
			if winner != "" {
				t.Error("multiple writers succeeded")
			}
			winner = value
		}
	}
	if data, err := os.ReadFile(path); err != nil || winner == "" || string(data) != "OTHER=x\nKEY="+winner+"\n" {
		t.Fatal("winning secret was not preserved")
	}
}

func TestWriteEnvSecretsIdempotentAndAtomicPreCheck(t *testing.T) {
	t.Run("identical existing values are idempotent no-op", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".env.local")
		initial := "STRADDLE_ENVIRONMENT=sandbox\nSTRADDLE_API_KEY=fixture_key\n"
		if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := WriteEnvSecrets(path, []EnvPair{
			{Key: "STRADDLE_ENVIRONMENT", Value: "sandbox"},
			{Key: "STRADDLE_API_KEY", Value: "fixture_key"},
		}, false, false, []string{"STRADDLE_API_KEY"})
		if err != nil {
			t.Fatalf("WriteEnvSecrets: %v", err)
		}
		if res.Written || !res.AlreadySet {
			t.Fatalf("result = %+v, want {Written:false AlreadySet:true}", res)
		}
		got, _ := os.ReadFile(path)
		if string(got) != initial {
			t.Fatalf("file changed on idempotent no-op: %q", got)
		}
	})

	t.Run("second key conflict leaves file byte-identical (zero partial writes)", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".env.local")
		initial := "STRADDLE_API_KEY=existing_other_key\n"
		if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := WriteEnvSecrets(path, []EnvPair{
			{Key: "STRADDLE_ENVIRONMENT", Value: "sandbox"},
			{Key: "STRADDLE_API_KEY", Value: "new_key"},
		}, false, false, []string{"STRADDLE_API_KEY"})
		if !errors.Is(err, ErrEnvKeyExists) {
			t.Fatalf("err = %v, want ErrEnvKeyExists", err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != initial {
			t.Fatalf("partial write occurred.\nwant: %q\ngot:  %q", initial, got)
		}
	})

	t.Run("rejects browser-bundled prefixes on key and in existing file", func(t *testing.T) {
		for _, prefix := range []string{"NEXT_PUBLIC_", "VITE_", "PUBLIC_", "REACT_APP_"} {
			path := filepath.Join(t.TempDir(), ".env.local")
			if _, err := WriteEnvSecrets(path, []EnvPair{{Key: prefix + "STRADDLE_API_KEY", Value: "k"}}, false, false, nil); err == nil {
				t.Fatalf("accepted browser-bundled key %sSTRADDLE_API_KEY", prefix)
			}
			existing := prefix + "STRADDLE_API_KEY=old_client_key\n"
			if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := WriteEnvSecrets(path, []EnvPair{
				{Key: "STRADDLE_ENVIRONMENT", Value: "sandbox"},
				{Key: "STRADDLE_API_KEY", Value: "server_key"},
			}, true, false, []string{"STRADDLE_API_KEY"}); err == nil {
				t.Fatalf("failed to reject existing %sSTRADDLE_API_KEY in file", prefix)
			}
		}
	})
}

func TestReadEnvSecretRejectsDuplicateAssignmentsIncludingEmpty(t *testing.T) {
	secret := GenerateWebhookSecret()
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "value then empty", content: "STRADDLE_WEBHOOK_SECRET=" + secret + "\nSTRADDLE_WEBHOOK_SECRET=\n"},
		{name: "empty then value", content: "STRADDLE_WEBHOOK_SECRET=\nSTRADDLE_WEBHOOK_SECRET=" + secret + "\n"},
		{name: "two values", content: "STRADDLE_WEBHOOK_SECRET=" + secret + "\nSTRADDLE_WEBHOOK_SECRET=" + GenerateWebhookSecret() + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".env")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ReadEnvSecret(path, "STRADDLE_WEBHOOK_SECRET"); err == nil {
				t.Fatalf("expected duplicate error for %q", tc.content)
			}
		})
	}
}
