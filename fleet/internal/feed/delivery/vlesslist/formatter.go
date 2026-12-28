// Package vlesslist installs the legacy raw/base64 VLESS list formatter on
// the existing E08 HTTP boundary. It does not construct or authorize links.
package vlesslist

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
)

// New makes an unmounted delivery handler with the legacy VLESS formatter.
// The owner supplies the authorized Query and the same server-side base64
// choice as legacy subEncrypt, not a choice read from the request. The resolver
// must supply only client-safe VLESS lines for the verified public ingress.
func New(c delivery.Config, encodeBase64 bool) http.Handler {
	c.Formatter = formatter{encodeBase64: encodeBase64}
	return delivery.New(c)
}

type formatter struct{ encodeBase64 bool }

func (f formatter) Format(_ context.Context, header feed.Header, entries []string) (delivery.Formatted, error) {
	userinfo, ok := legacyUserinfo(header)
	if !ok || len(entries) == 0 {
		return delivery.Formatted{}, feed.ErrUnavailable
	}

	var body strings.Builder
	for _, entry := range entries {
		// The legacy externalProxy serializer may produce multiple VLESS lines
		// per fragment. Check framing, but do not parse/rebuild any URI or
		// infer from it whether an address is authorized/public.
		for line := range strings.SplitSeq(entry, "\n") {
			if !strings.HasPrefix(line, "vless://") || len(line) == len("vless://") ||
				strings.IndexFunc(line, func(r rune) bool { return r <= ' ' || r >= 0x7f }) >= 0 {
				return delivery.Formatted{}, feed.ErrUnavailable
			}
		}
		body.WriteString(entry)
		body.WriteByte('\n')
	}

	// Match SUBController.subs: even the last fragment gets a newline,
	// then the whole list is optionally encoded with padded standard base64.
	result := body.String()
	if f.encodeBase64 {
		result = base64.StdEncoding.EncodeToString([]byte(result))
	}
	return delivery.Formatted{Body: result, SubscriptionUserinfo: userinfo, ContentType: "text/plain; charset=utf-8"}, nil
}

func legacyUserinfo(h feed.Header) (string, bool) {
	// The four legacy numeric fields have no unknown-usage marker. Omitting
	// fields also reads as zero in the existing hop parser. Do not represent
	// unknown usage or unresolved first-use expiry as measured zero/no expiry.
	if h.Usage.Reason != "" || h.PendingDurationMs != "" {
		return "", false
	}
	up, upOK := legacyBytes(h.Usage.UpBytes)
	down, downOK := legacyBytes(h.Usage.DownBytes)
	var total int64 // legacy 0 means no quota; CF's explicit finite 0 is different
	if h.QuotaBytes != "" {
		var ok bool
		if total, ok = legacyBytes(h.QuotaBytes); !ok || total == 0 {
			return "", false
		}
	}
	var expire int64 // legacy 0 means no expiry
	if h.ExpiresAt != nil {
		expire = h.ExpiresAt.Unix()
		if expire <= 0 {
			return "", false
		}
	}
	if !upOK || !downOK {
		return "", false
	}
	return fmt.Sprintf("upload=%d; download=%d; total=%d; expire=%d", up, down, total, expire), true
}

func legacyBytes(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n >= 0 && strconv.FormatInt(n, 10) == s
}
