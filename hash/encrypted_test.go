package hash_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/hash"
)

type hook struct {
	URL    string        `json:"url"`
	Secret string        `json:"secret"`
	Wait   time.Duration `json:"wait"`
}

type token string

type column interface {
	EncryptColumn(ctx context.Context) (string, error)
}

// open returns the plaintext of a stored column.
func open(ctx context.Context, t *testing.T, stored string) string {
	t.Helper()
	sealed, err := base64.StdEncoding.DecodeString(stored)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := hash.Decrypt(ctx, sealed)
	if err != nil {
		t.Fatal(err)
	}
	return string(plain)
}

func TestEncryptedStoresTextForStringsAndJSONForOtherTypes(t *testing.T) {
	if err := run(t, map[string]string{"HASH_KEY": newKey(t)}, func(ctx context.Context) {
		h := hook{URL: "https://example.com", Secret: "s3", Wait: time.Second}
		for _, tc := range []struct {
			value column
			want  string
		}{
			{hash.NewEncrypted("ghp_secret"), "ghp_secret"},
			{hash.NewEncrypted(token("ghp_secret")), "ghp_secret"},
			{hash.NewEncrypted(""), ""},
			{hash.NewEncrypted([]string{"a", "b"}), `["a","b"]`},
			{hash.NewEncrypted(h), `{"url":"https://example.com","secret":"s3","wait":"1s"}`},
		} {
			stored, err := tc.value.EncryptColumn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := open(ctx, t, stored); got != tc.want {
				t.Errorf("%T stores %q, want %q", tc.value, got, tc.want)
			}
			if again, _ := tc.value.EncryptColumn(ctx); again == stored {
				t.Errorf("two encryptions of a %T are equal: the nonce isn't random", tc.value)
			}
		}
		stored, _ := hash.NewEncrypted(h).EncryptColumn(ctx)
		var back hash.Encrypted[hook]
		if err := back.DecryptColumn(ctx, stored); err != nil || back.Value != h || back.UsesPreviousKey() {
			t.Errorf("DecryptColumn = %+v, %v", back.Value, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEncryptedFailuresHoldNoValue(t *testing.T) {
	if err := run(t, map[string]string{"HASH_KEY": newKey(t)}, func(ctx context.Context) {
		stored, err := hash.NewEncrypted("123456").EncryptColumn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		codes := hash.NewEncrypted([]string{"kept"})
		if err := codes.DecryptColumn(ctx, stored); err == nil || strings.Contains(err.Error(), "123456") || !strings.Contains(err.Error(), "[]string") {
			t.Errorf("DecryptColumn into another type = %v", err)
		}
		tampered := "A" + stored[1:]
		if tampered == stored {
			tampered = "B" + stored[1:]
		}
		for _, bad := range []string{"", "not base64!", tampered, stored[:len(stored)-4]} {
			if err := codes.DecryptColumn(ctx, bad); !errors.Is(err, hash.ErrDecrypt) {
				t.Errorf("DecryptColumn(%q) = %v, want ErrDecrypt", bad, err)
			}
		}
		if len(codes.Value) != 1 || codes.Value[0] != "kept" {
			t.Errorf("a failed DecryptColumn left %v", codes.Value)
		}
		if _, err := hash.NewEncrypted(refuses{}).EncryptColumn(ctx); err == nil || strings.Contains(err.Error(), "ghp_secret") {
			t.Errorf("EncryptColumn of a value without JSON = %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, nil, func(ctx context.Context) {
		var e hash.Encrypted[string]
		if _, err := e.EncryptColumn(ctx); !errors.Is(err, hash.ErrNoKey) {
			t.Errorf("EncryptColumn without HASH_KEY = %v, want ErrNoKey", err)
		}
		if err := e.DecryptColumn(ctx, ""); !errors.Is(err, hash.ErrNoKey) {
			t.Errorf("DecryptColumn without HASH_KEY = %v, want ErrNoKey", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := hash.NewEncrypted("x").EncryptColumn(context.Background()); err == nil {
		t.Error("EncryptColumn outside a command succeeded")
	}
}

type refuses struct{}

func (refuses) MarshalJSON() ([]byte, error) { return nil, errors.New("cannot encode ghp_secret") }

func TestEncryptedStaysOutOfJSONAndLogs(t *testing.T) {
	type account struct {
		Name  string
		Token hash.Encrypted[string]
	}
	a := account{Name: "ana", Token: hash.NewEncrypted("ghp_secret")}
	if out, err := json.Marshal(a); err == nil || !strings.Contains(err.Error(), `json:"-"`) {
		t.Errorf("json.Marshal = %s, %v", out, err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		got := fmt.Sprintf(verb, a) + fmt.Sprintf(verb, a.Token) + fmt.Sprintf(verb, &a.Token)
		if strings.Contains(got, "ghp_secret") || strings.Contains(got, fmt.Sprintf("%x", "ghp_secret")) || strings.Count(got, "Encrypted([redacted])") != 3 {
			t.Errorf("%s prints %s", verb, got)
		}
	}
	var out bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&out, nil), slog.NewJSONHandler(&out, nil)} {
		out.Reset()
		slog.New(h).Info("account", "token", a.Token, "account", a)
		if strings.Contains(out.String(), "ghp_secret") || !strings.Contains(out.String(), "Encrypted([redacted])") {
			t.Errorf("%T logs %s", h, out.String())
		}
	}
	if err := new(hash.Encrypted[string]).Scan("x"); err == nil {
		t.Error("Scan without a ctx succeeded")
	}
}
