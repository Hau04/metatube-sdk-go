package javdb

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// X-JD v2 request signing. The scheme is adapted from FlanChanXwO/javdb-cli
// (github.com/FlanChanXwO/javdb-cli, MIT), which documents it:
//
// the signed payload joins eight lines with "\n" (no trailing newline):
//
//	JD2
//	{METHOD}
//	{path}
//	{urlencoded query}
//	{sha256hex(body)}
//	{ts}
//	{nonce}
//	{device_id, or the app key id while registering a device}
//
// and the x-jd-sign header carries HMAC-SHA256(payload, device_secret)
// as lowercase hex. Since December 2026 the API rejects the old
// jdsignature scheme entirely, so every request must be signed this way.
const (
	signVersion = "JD2"

	// appKeyID and appKey are the public app identifiers used only when
	// registering a new device; afterwards requests are signed with the
	// server-issued device credentials.
	appKeyID = "zgderkluz0"
	appKey   = "e1184d85e8e82e466ecc6d6932462eeae0ef6856f15288222234d107b1f812b6"

	headerDevice = "x-jd-device"
	headerKey    = "x-jd-key"
	headerNonce  = "x-jd-nonce"
	headerSign   = "x-jd-sign"
	headerTS     = "x-jd-ts"
)

// signRequest returns the x-jd-sign value for one request. id and secret are
// the device's device_id/device_secret, or appKeyID/appKey when registering.
// query is the urlencoded query without a leading "?"; body must match the
// bytes actually sent. A non-positive ts selects the current second.
func signRequest(id, secret, method, path, query string, body []byte, ts int64, nonce string) string {
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	sum := sha256.Sum256(body)
	message := strings.Join([]string{
		signVersion,
		method,
		path,
		query,
		hex.EncodeToString(sum[:]),
		strconv.FormatInt(ts, 10),
		nonce,
		id,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

// randomNonce returns a 32-character lowercase hex nonce.
func randomNonce() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}
