package services

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

func blockMAC(blockHash common.Hash, secret string) []byte {
	mac := hmac.New(sha512.New, []byte(secret))
	mac.Write(blockHash.Bytes())
	return mac.Sum(nil)
}

func HashBlock(blockHash common.Hash, secret string) string {
	return hex.EncodeToString(blockMAC(blockHash, secret))
}

// TOTPCode applies RFC 4226 dynamic truncation to a MAC and returns 6 digits.
func TOTPCode(mac []byte) string {
	offset := mac[len(mac)-1] & 0x0f
	binary := int(mac[offset]&0x7f)<<24 |
		int(mac[offset+1]&0xff)<<16 |
		int(mac[offset+2]&0xff)<<8 |
		int(mac[offset+3]&0xff)
	return fmt.Sprintf("%06d", binary%1_000_000)
}

func HashToTOTP(blockHash common.Hash, secret string) string {
	return TOTPCode(blockMAC(blockHash, secret))
}

// DeriveSecret returns the per-account shared secret. Accounts are not stored:
// the secret is derived as HMAC-SHA256(master, account), so the benchmark client
// can create any number of accounts without a registration step. The empty
// account maps to the master secret itself, which keeps the original
// single-secret behaviour (`{"otp": ...}` without an account) working.
func DeriveSecret(master, account string) string {
	if account == "" {
		return master
	}
	mac := hmac.New(sha256.New, []byte(master))
	mac.Write([]byte(account))
	return hex.EncodeToString(mac.Sum(nil))
}
