package fleet

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func appKeyPEM(t *testing.T, pkcs8 bool) ([]byte, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	var der []byte
	var blockType string
	if pkcs8 {
		der, err = x509.MarshalPKCS8PrivateKey(key)
		blockType = "PRIVATE KEY"
	} else {
		der = x509.MarshalPKCS1PrivateKey(key)
		blockType = "RSA PRIVATE KEY"
	}
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), key
}

// appServer checks the RS256 signature and the claims of every App JWT and
// hands out tokens; it records the requests for cache and retry assertions.
func appServer(t *testing.T, key *rsa.PrivateKey, appID int64, respond func(call int) (int, string, string)) (*httptest.Server, *int) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != fmt.Sprintf("/app/installations/%d/access_tokens", appID+1000) || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		if len(parts) != 3 {
			t.Error("malformed JWT")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
			t.Error("JWT signature does not verify")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var claims struct {
			Iss string `json:"iss"`
			Iat int64  `json:"iat"`
			Exp int64  `json:"exp"`
		}
		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
		if err := json.Unmarshal(payload, &claims); err != nil {
			t.Errorf("bad claims: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if claims.Iss != fmt.Sprint(appID) || claims.Exp != claims.Iat+600 {
			t.Errorf("claims %v", claims)
		}
		now := time.Now().Unix()
		if claims.Iat > now || claims.Exp <= now {
			t.Errorf("claims %v against now %d", claims, now)
		}
		code, token, expires := respond(calls)
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"token":%q,"expires_at":%q}`, token, expires)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestAppToken(t *testing.T) {
	keyPEM, key := appKeyPEM(t, false)
	appID, installation := int64(77), int64(1077)
	later := func(ttl time.Duration) string {
		return time.Now().Add(ttl).UTC().Format(time.RFC3339)
	}

	// Every answer expires in 4 minutes: below the 5-minute refresh
	// threshold, so each call refreshes until the server fails. Then the
	// old token stays and the next immediate call is not retried.
	respond := func(call int) (int, string, string) {
		switch call {
		case 1:
			return 201, "T1", later(4 * time.Minute)
		case 2:
			return 201, "T2", later(4 * time.Minute)
		default:
			return 500, "", ""
		}
	}
	srv, calls := appServer(t, key, appID, respond)
	get, err := AppToken(srv.URL, appID, installation, keyPEM)
	if err != nil {
		t.Fatalf("AppToken() = %v", err)
	}
	if tok := get(); tok != "T1" {
		t.Fatalf("first token %q", tok)
	}
	// T1 is short-lived: refreshed to T2.
	if tok := get(); tok != "T2" {
		t.Fatalf("refreshed token %q", tok)
	}
	// Server now fails: keep T2.
	if tok := get(); tok != "T2" {
		t.Fatalf("token after failure %q", tok)
	}
	if tok := get(); tok != "T2" || *calls != 3 {
		t.Fatalf("retry happened too early: token %q, calls %d", tok, *calls)
	}
}

func TestAppTokenPKCS8(t *testing.T) {
	keyPEM, key := appKeyPEM(t, true)
	appID := int64(88)
	respond := func(call int) (int, string, string) {
		return 201, "T8", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	}
	srv, calls := appServer(t, key, appID, respond)
	get, err := AppToken(srv.URL, appID, appID+1000, keyPEM)
	if err != nil {
		t.Fatalf("AppToken() = %v", err)
	}
	if tok := get(); tok != "T8" {
		t.Fatalf("token %q", tok)
	}
	if tok := get(); tok != "T8" || *calls != 1 {
		t.Fatalf("not cached: token %q, calls %d", tok, *calls)
	}
}

func TestAppTokenBadKey(t *testing.T) {
	tests := []struct {
		name string
		key  []byte
	}{
		{"not pem", []byte("nonsense")},
		{"empty pem", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY"})},
		{"not rsa", func() []byte {
			k, err := rsa.GenerateKey(rand.Reader, 1024)
			if err != nil {
				panic(err)
			}
			der, _ := x509.MarshalPKCS8PrivateKey(k)
			// ECDSA-shaped garbage: der is fine, so truncate instead.
			return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der[:len(der)-8]})
		}()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := AppToken("http://unused", 1, 1, tt.key); err == nil {
				t.Fatal("want error")
			}
		})
	}
}
