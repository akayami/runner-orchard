package fleet

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"log"
	"sync"
	"time"
)

// AppToken returns a token source for a GitHub App installation. An App has its
// own request limit, separate from any user's tokens.
func AppToken(base string, appID, installation int64, keyPEM []byte) (func() string, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, fmt.Errorf("invalid GitHub App key")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("invalid GitHub App key")
		}
		var ok bool
		if key, ok = parsed.(*rsa.PrivateKey); !ok {
			return nil, fmt.Errorf("the GitHub App key is not an RSA key")
		}
	}
	var mu sync.Mutex
	var token string
	var expires, retry time.Time
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if now.Before(expires.Add(-5*time.Minute)) || now.Before(retry) {
			return token
		}
		signed, err := appJWT(key, appID, now)
		if err == nil {
			var out struct {
				Token   string    `json:"token"`
				Expires time.Time `json:"expires_at"`
			}
			client := NewGitHub(func() string { return signed })
			client.Base = base
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err = client.call(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", installation), nil, &out); err == nil && out.Token == "" {
				err = fmt.Errorf("empty token")
			}
			if err == nil {
				token, expires = out.Token, out.Expires
				return token
			}
		}
		log.Printf("cannot refresh the GitHub App token: %v", err)
		retry = now.Add(15 * time.Second)
		return token
	}, nil
}

func appJWT(key *rsa.PrivateKey, appID int64, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	text := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." +
		enc.EncodeToString(fmt.Appendf(nil, `{"iat":%d,"exp":%d,"iss":"%d"}`, now.Add(-time.Minute).Unix(), now.Add(9*time.Minute).Unix(), appID))
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return text + "." + enc.EncodeToString(sig), nil
}
