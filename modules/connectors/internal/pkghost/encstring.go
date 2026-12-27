package pkghost

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	bitwardenAccessTokenSalt = "bitwarden-accesstoken"
	bitwardenAccessTokenInfo = "sm-access-token"
	bitwardenSeedBytes       = 16
	bitwardenKeyBytes        = 64
	bitwardenEncKeyBytes     = 32
)

// ErrInvalidMAC means an EncString's HMAC-SHA256 tag did not match its IV and
// ciphertext, so decryption was refused before touching the cipher.
var ErrInvalidMAC = errors.New("encstring MAC verification failed")

type bitwardenToken struct {
	clientSecret string
	seedB64      string
	seed         []byte
}

// parseBitwardenToken parses a Bitwarden Secrets Manager access token of the
// form "0.<client_id>.<client_secret>:<base64_16_byte_seed>".
func parseBitwardenToken(raw []byte) (bitwardenToken, error) {
	head, seedB64, ok := strings.Cut(strings.TrimSpace(string(raw)), ":")
	if !ok {
		return bitwardenToken{}, errors.New("access token has no encryption key")
	}
	parts := strings.Split(head, ".")
	if len(parts) != 3 || parts[0] != "0" || parts[1] == "" || parts[2] == "" {
		return bitwardenToken{}, errors.New("access token must be version 0.<id>.<secret>:<key>")
	}
	seed, err := decodeBase64(seedB64)
	if err != nil {
		return bitwardenToken{}, fmt.Errorf("access token key is not base64: %w", err)
	}
	if len(seed) != bitwardenSeedBytes {
		return bitwardenToken{}, fmt.Errorf("access token key is %d bytes, want %d", len(seed), bitwardenSeedBytes)
	}
	return bitwardenToken{clientSecret: parts[2], seedB64: seedB64, seed: seed}, nil
}

// deriveBitwardenAccessTokenKey derives the 64-byte AES-256-CBC + HMAC-SHA256
// symmetric key (enc_key || mac_key) from a Bitwarden Secrets Manager access
// token, matching bitwarden-crypto's derive_shareable_key(seed, "accesstoken",
// Some("sm-access-token")).
func deriveBitwardenAccessTokenKey(raw []byte) (key []byte, secrets [][]byte, err error) {
	tok, err := parseBitwardenToken(raw)
	if err != nil {
		return nil, nil, err
	}
	key, err = hkdf.Key(sha256.New, tok.seed, []byte(bitwardenAccessTokenSalt), bitwardenAccessTokenInfo, bitwardenKeyBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("derive access token key: %w", err)
	}
	secrets = [][]byte{
		[]byte(tok.clientSecret),
		[]byte(url.QueryEscape(tok.clientSecret)),
		[]byte(tok.seedB64),
		tok.seed,
		key,
	}
	return key, secrets, nil
}

// bitwardenTokenFragments returns the sensitive substrings of a Bitwarden
// access token when raw matches that shape, so scrubbing catches them even
// when a script sends client_secret separately in a form body.
func bitwardenTokenFragments(raw []byte) [][]byte {
	tok, err := parseBitwardenToken(raw)
	if err != nil {
		return nil
	}
	return [][]byte{
		[]byte(tok.clientSecret),
		[]byte(url.QueryEscape(tok.clientSecret)),
		[]byte(tok.seedB64),
	}
}

type parsedEncString struct {
	iv  []byte
	ct  []byte
	mac []byte
}

func parseEncString(enc string, limit int) (parsedEncString, error) {
	body, ok := strings.CutPrefix(strings.TrimSpace(enc), "2.")
	if !ok {
		return parsedEncString{}, errors.New("encstring must use type 2 (AES-256-CBC + HMAC-SHA256)")
	}
	parts := strings.Split(body, "|")
	if len(parts) != 3 {
		return parsedEncString{}, errors.New("encstring must have iv, ciphertext and mac parts")
	}
	iv, err := decodeBase64(parts[0])
	if err != nil || len(iv) != aes.BlockSize {
		return parsedEncString{}, errors.New("encstring IV must be 16 base64 bytes")
	}
	ct, err := decodeBase64(parts[1])
	if err != nil || len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return parsedEncString{}, errors.New("encstring ciphertext must be a non-empty multiple of 16 bytes")
	}
	if len(ct) > limit+aes.BlockSize {
		return parsedEncString{}, fmt.Errorf("encstring ciphertext exceeds %d bytes: %w", limit, ErrOverCap)
	}
	mac, err := decodeBase64(parts[2])
	if err != nil || len(mac) != sha256.Size {
		return parsedEncString{}, errors.New("encstring MAC must be 32 base64 bytes")
	}
	return parsedEncString{iv: iv, ct: ct, mac: mac}, nil
}

func unpadPKCS7(plain []byte) ([]byte, error) {
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("encstring padding is invalid")
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return nil, errors.New("encstring padding is invalid")
		}
	}
	return plain[:len(plain)-pad], nil
}

// decryptEncString verifies and decrypts a Bitwarden EncString type 2
// ("2.<iv>|<ciphertext>|<mac>") using a 64-byte composite key (32-byte
// AES-256-CBC key followed by 32-byte HMAC-SHA256 key). The MAC over iv || ct
// is checked in constant time before any decryption runs.
func decryptEncString(key []byte, enc string, limit int) ([]byte, error) {
	if len(key) != bitwardenKeyBytes {
		return nil, fmt.Errorf("encstring key is %d bytes, want %d", len(key), bitwardenKeyBytes)
	}
	parsed, err := parseEncString(enc, limit)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, key[bitwardenEncKeyBytes:])
	m.Write(parsed.iv)
	m.Write(parsed.ct)
	if !hmac.Equal(m.Sum(nil), parsed.mac) {
		return nil, ErrInvalidMAC
	}
	block, err := aes.NewCipher(key[:bitwardenEncKeyBytes])
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(parsed.ct))
	cipher.NewCBCDecrypter(block, parsed.iv).CryptBlocks(plain, parsed.ct)
	plain, err = unpadPKCS7(plain)
	if err != nil {
		return nil, err
	}
	if len(plain) > limit {
		return nil, fmt.Errorf("plaintext is over %d bytes: %w", limit, ErrOverCap)
	}
	return plain, nil
}

// decryptBitwardenEnvelopeKey opens the identity endpoint's encrypted_payload
// with the access token's derived key and returns the 64-byte organization
// symmetric key inside it without exposing it to the script.
func decryptBitwardenEnvelopeKey(tokenKey []byte, envelope string, limit int) ([]byte, error) {
	plain, err := decryptEncString(tokenKey, envelope, limit)
	if err != nil {
		return nil, fmt.Errorf("open encrypted payload: %w", err)
	}
	var payload struct {
		EncryptionKey string `json:"encryptionKey"`
	}
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, fmt.Errorf("decode encrypted payload: %w", err)
	}
	orgKey, err := decodeBase64(payload.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("decode organization key: %w", err)
	}
	if len(orgKey) != bitwardenKeyBytes {
		return nil, fmt.Errorf("organization key is %d bytes, want %d", len(orgKey), bitwardenKeyBytes)
	}
	return orgKey, nil
}

func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if out, err := base64.StdEncoding.DecodeString(s); err == nil {
		return out, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
