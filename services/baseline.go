package services

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/binary"
	"log"
	"time"
)

// Baselines for the testbed comparison (R13): TOTP (RFC 6238) and HOTP
// (RFC 4226), verified by the same server process, with the same per-account
// secret, the same HMAC-SHA-512 and dynamic truncation to 6 digits, the same
// consumed-state store and the same attempt limiter as WB-OTP. Only the moving
// factor differs: a 30-s time step or a per-account counter instead of a block
// hash. RFC 6238 allows HMAC-SHA-512; HOTP is specified with SHA-1, and we use
// SHA-512 so that the three schemes differ only in the moving factor.

const (
	SchemeWBOTP = "wbotp"
	SchemeTOTP  = "totp"
	SchemeHOTP  = "hotp"
)

func counterMAC(counter uint64, secret string) []byte {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha512.New, []byte(secret))
	mac.Write(msg[:])
	return mac.Sum(nil)
}

// CounterCode is the 6-digit code for an 8-byte big-endian moving factor
// (HOTP counter or TOTP time step).
func CounterCode(counter uint64, secret string) string { return TOTPCode(counterMAC(counter, secret)) }

// TOTPStep is the RFC 6238 time step T = floor((t - T0) / X) with T0 = 0.
func TOTPStep(t time.Time, step time.Duration) uint64 {
	if t.Unix() < 0 {
		return 0
	}
	return uint64(t.UnixNano() / int64(step))
}

// TOTPCodeAt is the code a client whose clock reads t computes.
func TOTPCodeAt(t time.Time, step time.Duration, secret string) string {
	return CounterCode(TOTPStep(t, step), secret)
}

// verifyTOTP accepts a code for any step in [T-k, T+k] around the server's
// current step T, and, as RFC 6238 Section 5.2 requires, only for a step above
// the last one accepted for the account.
func (b *Blockchain) verifyTOTP(ctx context.Context, account, client, otp string, start time.Time) VerifyResponse {
	rt := b.runtimeConfig()
	now := start.Add(time.Duration(rt.ClockOffsetMs) * time.Millisecond)
	step := time.Duration(rt.TOTPStepMs) * time.Millisecond
	if step <= 0 {
		step = 30 * time.Second
	}
	k := uint64(max(rt.TOTPWindow, 0))
	cur := TOTPStep(now, step)
	resp := VerifyResponse{Scheme: SchemeTOTP, OTP: otp, Account: account, Tip: cur, Window: int(2*k + 1)}

	keys := rt.Limiter.Keys(SchemeTOTP, account, client)
	if !b.acquire(ctx, keys, &resp) {
		return resp
	}
	storeKey := SchemeTOTP + ":" + account
	var last uint64
	if rt.ReplayCheck {
		var err error
		if last, err = b.store.Last(ctx, storeKey); err != nil {
			log.Printf("consumed-state read failed: %v", err)
			resp.Reason = ReasonError
			b.release(ctx, keys)
			return resp
		}
	}
	secret := DeriveSecret(b.cfg.MasterSecret, account)
	found, replayHit := false, false
	var match uint64
	lo := cur - min(k, cur)
	for s := lo; s <= cur+k; s++ {
		if subtle.ConstantTimeCompare([]byte(otp), []byte(CounterCode(s, secret))) != 1 {
			continue
		}
		if rt.ReplayCheck && s <= last {
			replayHit = true
			continue
		}
		if !found || s < match {
			match, found = s, true
		}
	}
	b.finishCounter(ctx, &resp, keys, storeKey, found, replayHit, rt.ReplayCheck, last, match, match,
		func(cur uint64) bool { return match > cur })
	if resp.Valid {
		resp.Offset = int64(match) - int64(cur)
	}
	return resp
}

// verifyHOTP accepts a code for any counter in [n, n+L-1], where n is the next
// counter the server expects for the account, and then sets n to the matched
// counter plus one (RFC 4226 Section 7.4, look-ahead resynchronization).
func (b *Blockchain) verifyHOTP(ctx context.Context, account, client, otp string, start time.Time) VerifyResponse {
	rt := b.runtimeConfig()
	look := uint64(max(rt.HOTPLookahead, 1))
	resp := VerifyResponse{Scheme: SchemeHOTP, OTP: otp, Account: account, Window: int(look)}

	keys := rt.Limiter.Keys(SchemeHOTP, account, client)
	if !b.acquire(ctx, keys, &resp) {
		return resp
	}
	storeKey := SchemeHOTP + ":" + account
	next, err := b.store.Last(ctx, storeKey) // missing account: counter 0 expected
	if err != nil {
		log.Printf("consumed-state read failed: %v", err)
		resp.Reason = ReasonError
		b.release(ctx, keys)
		return resp
	}
	resp.Tip = next
	secret := DeriveSecret(b.cfg.MasterSecret, account)
	found := false
	var match uint64
	for c := next; c < next+look; c++ {
		if subtle.ConstantTimeCompare([]byte(otp), []byte(CounterCode(c, secret))) == 1 && !found {
			match, found = c, true
		}
	}
	// The stored value is the next expected counter, so a match at c advances
	// it to c+1; a concurrent request that already moved it past c wins.
	b.finishCounter(ctx, &resp, keys, storeKey, found, false, true, next, match+1, match,
		func(cur uint64) bool { return match >= cur })
	if resp.Valid {
		resp.Offset = int64(match) - int64(next)
	}
	return resp
}

// finishCounter applies the consumed-state CAS for TOTP/HOTP and sets the
// decision. height is the matched step or counter reported to the client.
func (b *Blockchain) finishCounter(ctx context.Context, resp *VerifyResponse, keys []LimitKey, storeKey string,
	found, replayHit, replayCheck bool, last, target, height uint64, stillValid func(uint64) bool) {
	switch {
	case found && !replayCheck:
		resp.Valid, resp.Height = true, height
	case found:
		ok, reason, retries := b.advance(ctx, storeKey, last, target, stillValid)
		resp.CASRetries = retries
		if ok {
			resp.Valid, resp.Height = true, height
		} else {
			resp.Reason = reason
		}
	case replayHit:
		resp.Reason = ReasonReplay
	default:
		resp.Reason = ReasonNoMatch
	}
	if resp.Valid || resp.Reason == ReasonError {
		b.release(ctx, keys)
	}
}
