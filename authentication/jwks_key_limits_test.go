package authentication

import (
	"context"
	"encoding/base64"
	"errors"
	"math/big"
	"testing"

	"github.com/go-jose/go-jose/v4"
)

func TestJWKSKeyEncodingLimits(t *testing.T) {
	modulus := func(bits uint) string {
		n := new(big.Int).Lsh(big.NewInt(1), bits-1)
		return base64.RawURLEncoding.EncodeToString(n.SetBit(n, 0, 1).Bytes())
	}
	tests := []struct {
		name     string
		modulus  string
		accepted bool
	}{
		{name: "largest modulus", modulus: modulus(4096), accepted: true},
		{name: "oversized modulus", modulus: modulus(4097)},
		{name: "padded modulus", modulus: modulus(4096) + "="},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := policyDocument(t, map[string]any{"kty": "RSA", "kid": "known", "alg": "RS256", "n": tc.modulus, "e": "AQAB"})
			withPolicy := policySource(t, body, []string{"RS256"})
			withoutPolicy := policySource(t, body, []string{"RS256"})
			withoutPolicy.verificationPolicy = nil
			for name, source := range map[string]*KeySourceJWKS{"policy": withPolicy, "no policy": withoutPolicy} {
				if err := source.Start(context.Background()); (err == nil) != tc.accepted {
					t.Errorf("%s: accepted = %t, want %t: %v", name, err == nil, tc.accepted, err)
				}
			}
		})
	}
}

// An oversized private key must be rejected before its costly RSA validation.
func TestJWKSRejectsOversizedPrivateKeyWithoutPolicy(t *testing.T) {
	large := base64.RawURLEncoding.EncodeToString(new(big.Int).SetBit(big.NewInt(1), 8191, 1).Bytes())
	source := policySource(t, policyDocument(t, map[string]any{
		"kty": "RSA", "kid": "known", "n": large, "e": "AQAB", "d": "AQ", "p": large, "q": "AQ",
	}), []string{"RS256"})
	source.verificationPolicy = nil
	if err := source.Start(context.Background()); !errors.Is(err, jose.ErrUnsupportedKeyType) {
		t.Fatalf("oversized private key was not rejected by its size: %v", err)
	}
}
