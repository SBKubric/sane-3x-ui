// Package usagewire adapts CE UsageBatch and UsageAck to the E07 usage store.
package usagewire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/accounting/pgstore"
)

// Store applies the batch and returns its authenticated stream's highest
// durable contiguous sequence. A nil error certifies the commit (or replay).
type Store interface {
	ApplyUsage(context.Context, pgstore.UsageScope, accounting.Batch) (uint64, error)
}

var _ Store = (*pgstore.Store)(nil)

// Apply accepts one CE UsageBatch and returns a CE UsageAck only after the
// store confirms a durable result. It never retries. The caller must verify
// the current assigned REAL, resolve scope independently, and hold its fence
// through the call, including replay. See README.md for the caller contract.
func Apply(ctx context.Context, store Store, scope pgstore.UsageScope, body []byte) ([]byte, error) {
	batch, err := decodeBatch(body)
	if err != nil {
		return nil, err
	}
	incarnation := scope.Issuer.Incarnation
	if !uuid.MatchString(incarnation) {
		return nil, accounting.ErrScope
	}
	if batch.Incarnation != incarnation {
		return nil, accounting.ErrStale
	}
	for i, event := range batch.Events {
		// Subtract instead of adding to firstSeq, which could wrap uint64.
		if event.Seq < batch.FirstSeq || event.Seq-batch.FirstSeq != uint64(i) {
			return nil, accounting.ErrConflict
		}
	}
	if store == nil {
		return nil, accounting.ErrUnavailable
	}
	last := batch.Events[len(batch.Events)-1].Seq
	ack, err := store.ApplyUsage(ctx, scope, batch)
	if err != nil {
		return nil, safeStoreError(err)
	}
	if ack < last {
		return nil, accounting.ErrUnavailable
	}
	// An exact replay of a prefix can return a cursor ahead of last.
	return json.Marshal(struct {
		Seq         string `json:"ackSeq"`
		Incarnation string `json:"agentIncarnation"`
	}{strconv.FormatUint(ack, 10), incarnation})
}

func safeStoreError(err error) error {
	// Preserve recognized error classes, never store/driver messages or
	// wrapped details. Overflow wraps Conflict, so the order matters.
	for _, known := range [...]error{
		context.Canceled, context.DeadlineExceeded, accounting.ErrScope, accounting.ErrStale,
		accounting.ErrInvalid, accounting.ErrOverflow, accounting.ErrConflict, accounting.ErrIdempotency,
	} {
		if errors.Is(err, known) {
			return known
		}
	}
	return accounting.ErrUnavailable
}

var (
	uuid      = regexp.MustCompile(`\A[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\z`)
	decimal   = regexp.MustCompile(`\A(?:0|[1-9][0-9]*)\z`)
	timestamp = regexp.MustCompile(`\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z\z`)
)

type decoder struct {
	*json.Decoder
	overflow bool
}

func decodeBatch(body []byte) (accounting.Batch, error) {
	if !utf8.Valid(body) || !validUnicodeEscapes(body) {
		return accounting.Batch{}, accounting.ErrInvalid
	}
	d := decoder{Decoder: json.NewDecoder(bytes.NewReader(body))}
	d.UseNumber() // Even malformed numeric fields must never pass through float64.
	var b accounting.Batch
	if !d.object(map[string]func() bool{
		"agentIncarnation": func() bool { return d.text(&b.Incarnation, uuid.MatchString) },
		"firstSeq":         func() bool { return d.uint(&b.FirstSeq, true) },
		"events":           func() bool { return d.events(&b.Events) },
	}, "") {
		return accounting.Batch{}, accounting.ErrInvalid
	}
	if _, err := d.Token(); err != io.EOF {
		return accounting.Batch{}, accounting.ErrInvalid
	}
	if d.overflow {
		return accounting.Batch{}, accounting.ErrOverflow
	}
	return b, nil
}

func (d *decoder) events(out *[]accounting.Event) bool {
	if !d.delim('[') || !d.More() {
		return false
	}
	for d.More() {
		var e accounting.Event
		if !d.object(map[string]func() bool{
			"seq":               func() bool { return d.uint(&e.Seq, true) },
			"subscriptionId":    func() bool { return d.text(&e.Subscription, uuid.MatchString) },
			"localCredentialId": func() bool { return d.text(&e.LocalCredential, func(s string) bool { return s != "" }) },
			"quotaEpoch":        func() bool { return d.uint(&e.Epoch, false) },
			"grantId":           func() bool { return d.text(&e.GrantID, uuid.MatchString) },
			"upBytes":           func() bool { return d.uint(&e.Up, false) },
			"downBytes":         func() bool { return d.uint(&e.Down, false) },
			"observedAt":        func() bool { return d.instant(&e.ObservedAt) },
		}, "grantId") {
			return false
		}
		*out = append(*out, e)
	}
	return d.delim(']')
}

// Fields absent from the table are unknown or have already been visited.
// Tokens yield decoded keys, so a second spelling via an escape is a duplicate.
func (d *decoder) object(fields map[string]func() bool, optional string) bool {
	if !d.delim('{') {
		return false
	}
	for d.More() {
		key, ok := d.string()
		read := fields[key]
		if !ok || read == nil || !read() {
			return false
		}
		delete(fields, key)
	}
	delete(fields, optional)
	return len(fields) == 0 && d.delim('}')
}

func (d *decoder) delim(want json.Delim) bool {
	tok, err := d.Token()
	return err == nil && tok == want
}

func (d *decoder) string() (string, bool) {
	tok, err := d.Token()
	s, ok := tok.(string)
	return s, err == nil && ok
}

func (d *decoder) text(out *string, valid func(string) bool) bool {
	s, ok := d.string()
	if !ok || !valid(s) {
		return false
	}
	*out = s
	return true
}

func (d *decoder) uint(out *uint64, positive bool) bool {
	s, ok := d.string()
	if !ok || !decimal.MatchString(s) || (positive && s == "0") {
		return false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		// Lexically valid C0; keep reading so a malformed suffix is not
		// mistaken for an accounting range error.
		d.overflow = true
	}
	*out = n
	return true
}

func (d *decoder) instant(out *time.Time) bool {
	s, ok := d.string()
	if !ok || !timestamp.MatchString(s) || s[:4] == "0000" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return false
	}
	*out = t
	return true
}

// encoding/json substitutes U+FFFD for unpaired surrogates. That would
// silently change an opaque local ID and could alias a different binding.
// The decoder handles JSON grammar; this pass only checks the escapes it
// would otherwise replace, without rejecting an actual U+FFFD in a string.
func validUnicodeEscapes(b []byte) bool {
	for {
		i := bytes.IndexByte(b, '\\')
		if i == -1 {
			return true
		}
		b = b[i+1:]
		if len(b) == 0 {
			return false
		}
		if b[0] != 'u' {
			b = b[1:]
			continue
		}
		if len(b) < 5 {
			return false
		}
		unit, err := strconv.ParseUint(string(b[1:5]), 16, 16)
		if err != nil || (unit >= 0xDC00 && unit <= 0xDFFF) {
			return false
		}
		b = b[5:]
		if unit >= 0xD800 && unit <= 0xDBFF {
			if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(b[2:6]), 16, 16)
			if err != nil || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			b = b[6:]
		}
	}
}
