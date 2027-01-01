package pgread

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"reflect"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/delivery"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

const (
	sealedVersion  = 1
	sealedDomain   = "sane-3x-ui/fleet/feed/pgread/sealed-object/v1"
	maxPlaintext   = 4 << 20
	gcmOverhead    = 12 + 16 // random nonce prefix + tag (standard library layout)
	maxSealedBytes = maxPlaintext + gcmOverhead
)

// SealedSource returns the stored ciphertext for the exact key and protected
// reference using only the supplied transaction. It must never commit or roll
// back, and its result is never trusted before authentication and decoding.
type SealedSource func(context.Context, *sql.Tx, handoff.PublicationKey, string) ([]byte, error)

// ObjectCodec seals and opens immutable protected publications for private
// storage. It holds only an AEAD; the key is not retained and it renders as
// [REDACTED] under every fmt verb.
type ObjectCodec struct {
	aead cipher.AEAD
}

// Format implements fmt.Formatter.
func (ObjectCodec) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[REDACTED]")) }

// NewObjectCodec requires exactly 32 bytes that are not all zero: a dedicated
// key from the trusted server operator, never a bearer key. Rotate before 2^32
// seals per key across all writers (operational obligation).
func NewObjectCodec(key []byte) (*ObjectCodec, error) {
	if len(key) != 32 {
		return nil, feed.ErrUntrustedSnapshot
	}
	zero := true
	for _, b := range key {
		if b != 0 {
			zero = false
		}
	}
	if zero {
		return nil, feed.ErrUntrustedSnapshot
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, feed.ErrUntrustedSnapshot
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, feed.ErrUntrustedSnapshot
	}
	return &ObjectCodec{aead: aead}, nil
}

// sealedPayload is the private versioned plaintext: exactly Protected plus the
// format version. It is never CF wire.
type sealedPayload struct {
	Version     int
	Ref         string
	Publication handoff.Publication
	Fragments   []handoff.Fragment
	Missing     []handoff.FragmentKey
}

func validKey(pk handoff.PublicationKey) bool {
	s := pk.Scope
	return validScope(s) && s.AccountID != s.SubscriptionID && validDecimal(pk.Revision) && validText(pk.ObjectID)
}

func aadFor(pk handoff.PublicationKey, ref string) ([]byte, error) {
	s := pk.Scope
	return json.Marshal([]string{sealedDomain, s.AccountID, s.SubscriptionID, s.BearerRevision,
		s.Representation, pk.Revision, pk.ObjectID, ref})
}

func encodePayload(p sealedPayload) ([]byte, error) {
	b, err := json.Marshal(p)
	if err != nil || len(b) == 0 || len(b) > maxPlaintext {
		return nil, fail
	}
	return b, nil
}

// Seal encrypts obj for private storage. view must be the independent current
// owner view for the same publication; obj must be a previously acknowledged,
// shape-validated and provider-verified object with a stable immutable ref.
func (c *ObjectCodec) Seal(view handoff.OwnerView, obj Protected) (out []byte, err error) {
	defer func() {
		if recover() != nil || err != nil {
			out, err = nil, feed.ErrUntrustedSnapshot
		}
	}()
	if c == nil || c.aead == nil {
		return nil, fail
	}
	rc := view.Authority.Receipt
	if rc == nil || !validText(view.ObjectID) || !validUUID(obj.Ref) {
		return nil, fail
	}
	scope := delivery.ReadKey{AccountID: rc.AccountID, SubscriptionID: rc.SubscriptionID,
		BearerRevision: rc.BearerRevision, Representation: rc.Representation}
	pk := handoff.PublicationKey{Scope: scope, Revision: rc.Revision, ObjectID: view.ObjectID}
	if !validKey(pk) || obj.Publication.Key != pk {
		return nil, fail
	}
	if _, err := handoff.NewReadSet(handoff.Records{Scope: scope, Owner: view, Publication: obj.Publication,
		Fragments: obj.Fragments, Missing: obj.Missing}); err != nil {
		return nil, fail
	}
	p := sealedPayload{Version: sealedVersion, Ref: obj.Ref, Publication: obj.Publication,
		Fragments: obj.Fragments, Missing: obj.Missing}
	plain, err := encodePayload(p)
	if err != nil {
		return nil, fail
	}
	// Reject lossy round trips before encrypting.
	back, err := decodePayload(plain)
	if err != nil || !reflect.DeepEqual(back, p) {
		return nil, fail
	}
	aad, err := aadFor(pk, obj.Ref)
	if err != nil {
		return nil, fail
	}
	return c.aead.Seal(nil, nil, plain, aad), nil
}

func decodePayload(b []byte) (sealedPayload, error) {
	var p sealedPayload
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return sealedPayload{}, fail
	}
	if _, err := dec.Token(); err != io.EOF {
		return sealedPayload{}, fail
	}
	return p, nil
}

// Open authenticates and decodes sealed for exactly pk and ref. It does not
// prove fresh authority; callers still cross-check through New/NewReadSet.
func (c *ObjectCodec) Open(pk handoff.PublicationKey, ref string, sealed []byte) (out Protected, err error) {
	defer func() {
		if recover() != nil || err != nil {
			out, err = Protected{}, feed.ErrUntrustedSnapshot
		}
	}()
	if c == nil || c.aead == nil || !validKey(pk) || !validUUID(ref) ||
		len(sealed) <= gcmOverhead || len(sealed) > maxSealedBytes {
		return Protected{}, fail
	}
	aad, err := aadFor(pk, ref)
	if err != nil {
		return Protected{}, fail
	}
	plain, err := c.aead.Open(nil, nil, sealed, aad)
	if err != nil || len(plain) == 0 || len(plain) > maxPlaintext {
		return Protected{}, fail
	}
	p, err := decodePayload(plain)
	if err != nil || p.Version != sealedVersion {
		return Protected{}, fail
	}
	again, err := encodePayload(p)
	if err != nil || !bytes.Equal(again, plain) {
		return Protected{}, fail
	}
	if p.Ref != ref || p.Publication.Key != pk ||
		p.Publication.Snapshot.SubscriptionID != pk.Scope.SubscriptionID ||
		p.Publication.Snapshot.Revision != pk.Revision {
		return Protected{}, fail
	}
	return Protected{Ref: p.Ref, Publication: p.Publication, Fragments: p.Fragments, Missing: p.Missing}, nil
}

// Reader adapts the codec and a ciphertext source into an ObjectReader for
// New. The source is called once in the supplied transaction, never followed
// by another query, commit or rollback. Every failure is zero and exactly
// feed.ErrUntrustedSnapshot.
func (c *ObjectCodec) Reader(source SealedSource) ObjectReader {
	return func(ctx context.Context, tx *sql.Tx, pk handoff.PublicationKey, ref string) (out Protected, err error) {
		defer func() {
			if recover() != nil || err != nil {
				out, err = Protected{}, feed.ErrUntrustedSnapshot
			}
		}()
		if c == nil || c.aead == nil || source == nil || ctx == nil || tx == nil || ctx.Err() != nil ||
			!validKey(pk) || !validUUID(ref) {
			return Protected{}, fail
		}
		sealed, err := source(ctx, tx, pk, ref)
		if err != nil || ctx.Err() != nil {
			return Protected{}, fail
		}
		out, err = c.Open(pk, ref, sealed)
		if err != nil || ctx.Err() != nil {
			return Protected{}, fail
		}
		return out, nil
	}
}
