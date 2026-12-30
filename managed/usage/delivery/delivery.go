// Package delivery sends one durable REAL usage batch. It does not collect
// counters, authorize traffic, or schedule retries.
package delivery

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/managed/usage"
)

const (
	batchPath   = "/agent/v1/usage/batch"
	maxBody     = 1 << 20
	maxReply    = 4 << 10
	maxHeaders  = 16 << 10
	stepTimeout = 5 * time.Second
)

var (
	// ErrAhead means a cumulative ACK exceeded the durable sent prefix.
	ErrAhead     = errors.New("usage delivery: ACK beyond sent prefix")
	ErrConfig    = errors.New("usage delivery: invalid configuration")
	ErrAuthority = errors.New("usage delivery: no current REAL authority")
	ErrBatch     = errors.New("usage delivery: invalid or oversized batch")
	ErrTransport = errors.New("usage delivery: unconfirmed transport")
	ErrReceipt   = errors.New("usage delivery: unconfirmed receipt")
	ErrStore     = errors.New("usage delivery: local operation unconfirmed")
)

// Acquire must independently verify the configured origin, the SHA-256 of
// the actual client leaf DER and the entire current assigned REAL identity.
// On success hold that binding against replacement/revocation until release,
// returning its exclusive deadline. The guard must honor ctx.
type Acquire func(ctx context.Context, origin string, leafSHA256 [32]byte, issuer usage.Issuer) (until time.Time, release func(), err error)

// Config is trusted and immutable for the call. Roots is the dedicated
// server trust pool. Certificate is one static client chain and signing key.
type Config struct {
	Origin      string
	Roots       *x509.CertPool
	Certificate tls.Certificate
	Acquire     Acquire
	Limit       int // 1..4096 events; a batch must also fit in 1 MiB.
	// Recovery selects from sent+1 after ErrAhead instead of replaying the
	// first unacknowledged event. An empty recovery selection is not an ACK.
	Recovery bool
}

// Step sends at most one batch, returning a receipt only after the local ACK
// commits. A zero ACK with nil error means the selected range was empty.
// Errors never imply rollback; retry only under newly checked authority.
func Step(ctx context.Context, store *usage.Store, issuer usage.Issuer, cfg Config) (usage.Ack, error) {
	if ctx == nil || store == nil || cfg.Acquire == nil || cfg.Limit <= 0 || cfg.Limit > 4096 ||
		cfg.Roots == nil || cfg.Roots.Equal(x509.NewCertPool()) || len(cfg.Certificate.Certificate) == 0 {
		return usage.Ack{}, ErrConfig
	}
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return usage.Ack{}, err
	}

	if !validOrigin(cfg.Origin) {
		return usage.Ack{}, ErrConfig
	}
	leaf, err := x509.ParseCertificate(cfg.Certificate.Certificate[0])
	if err != nil || time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) {
		return usage.Ack{}, ErrConfig
	}
	if !allowsClientAuth(leaf) || !matchesKey(leaf, cfg.Certificate) {
		return usage.Ack{}, ErrConfig
	}
	cfg.Certificate.Leaf = leaf

	until, release, err := cfg.Acquire(ctx, cfg.Origin, sha256.Sum256(leaf.Raw), issuer)
	if err != nil || release == nil {
		return usage.Ack{}, failure(ctx, ErrAuthority)
	}
	defer release()
	if !time.Now().Before(until) {
		return usage.Ack{}, ErrAuthority
	}
	if leaf.NotAfter.Before(until) {
		until = leaf.NotAfter
	}
	ctx, cancelLease := context.WithDeadline(ctx, until)
	defer cancelLease()

	selectBatch := store.Pending
	if cfg.Recovery {
		selectBatch = store.PendingUnsent
	}
	batch, err := selectBatch(ctx, issuer, cfg.Limit)
	if err != nil {
		return usage.Ack{}, failure(ctx, ErrStore)
	}
	if len(batch.Events) == 0 {
		return usage.Ack{}, nil
	}
	req, err := request(ctx, cfg.Origin, batch)
	if err != nil {
		return usage.Ack{}, err
	}

	raw, err := exchange(ctx, req, cfg, func() error {
		return store.MarkSent(ctx, issuer, batch)
	})
	if err != nil {
		return usage.Ack{}, failure(ctx, err)
	}
	ack, err := decodeAck(raw, batch)
	if err != nil {
		return usage.Ack{}, err
	}
	if err := failure(ctx, nil); err != nil {
		return usage.Ack{}, err
	}
	if err := store.Acknowledge(ctx, issuer, ack); err != nil {
		if errors.Is(err, usage.ErrConflict) {
			return usage.Ack{}, ErrAhead
		}
		return usage.Ack{}, failure(ctx, ErrStore)
	}
	return ack, nil
}

func request(ctx context.Context, origin string, batch usage.Batch) (*http.Request, error) {
	// Bound the only variable-width opaque field before allocating escaped
	// JSON. The store can represent year zero; CE calendar validation cannot.
	remaining := maxBody
	for _, e := range batch.Events {
		if e.ObservedAt.Year() == 0 || len(e.LocalBinding) > remaining {
			return nil, ErrBatch
		}
		remaining -= len(e.LocalBinding)
	}
	body, err := json.Marshal(batch)
	if err != nil || len(body) > maxBody {
		return nil, ErrBatch
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+batchPath, bytes.NewReader(body))
	if err != nil {
		return nil, ErrConfig
	}
	req.Header.Set("Content-Type", "application/json")
	req.Close = true
	return req, nil
}

func failure(ctx context.Context, fallback error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return fallback
}

// One direct connection, no redirects, proxy, cookies, resumption or retry.
// Synchronous Write must complete before even an early response can count.
func exchange(ctx context.Context, req *http.Request, cfg Config, mark func() error) ([]byte, error) {
	host, port := req.URL.Hostname(), req.URL.Port()
	if port == "" {
		port = "443"
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, ErrTransport
	}
	var resp *http.Response
	defer func() {
		_ = raw.Close() // Never drain an unbounded error body from the network.
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if raw.SetDeadline(deadline) != nil {
		return nil, ErrTransport
	}
	requested := false
	conn := tls.Client(raw, &tls.Config{
		RootCAs: cfg.Roots, ServerName: host, MinVersion: tls.VersionTLS13,
		GetClientCertificate: func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			if err := cri.SupportsCertificate(&cfg.Certificate); err != nil {
				return nil, ErrTransport
			}
			requested = true
			return &cfg.Certificate, nil
		},
	})
	if conn.HandshakeContext(ctx) != nil || !requested || ctx.Err() != nil || req.Write(conn) != nil {
		return nil, ErrTransport
	}
	// A response head also rules out a late TLS 1.3 client-auth alert. Before
	// that point a lost response is ambiguous: leave even sent unchanged.
	wire := &io.LimitedReader{R: conn, N: maxHeaders + 1}
	reader := bufio.NewReader(wire)
	resp, err = http.ReadResponse(reader, req)
	if err != nil || wire.N+int64(reader.Buffered()) == 0 {
		return nil, ErrTransport
	}
	if mark() != nil {
		return nil, ErrStore
	}
	wire.N = maxReply + maxHeaders + 1 // bounded chunk framing as well as payload
	if resp.StatusCode != http.StatusOK || resp.Proto != "HTTP/1.1" || resp.ContentLength > maxReply ||
		len(resp.Header.Values("Content-Type")) != 1 || resp.Header.Get("Content-Type") != "application/json" ||
		len(resp.Header.Values("Content-Encoding")) != 0 || len(resp.Header.Values("Trailer")) != 0 || len(resp.Trailer) != 0 {
		return nil, ErrReceipt
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(data) > maxReply || wire.N == 0 || len(resp.Trailer) != 0 {
		return nil, ErrReceipt
	}
	return data, nil
}

// Token sees decoded keys (including escaped spellings), unlike a struct
// decoder which folds case and silently accepts duplicate members.
func decodeAck(raw []byte, batch usage.Batch) (usage.Ack, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return usage.Ack{}, ErrReceipt
	}
	var ack usage.Ack
	fields := map[string]*string{"agentIncarnation": &ack.Incarnation, "ackSeq": &ack.Seq}
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		dst := fields[key]
		if err != nil || !ok || dst == nil || d.Decode(dst) != nil {
			return usage.Ack{}, ErrReceipt
		}
		delete(fields, key)
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || len(fields) != 0 {
		return usage.Ack{}, ErrReceipt
	}
	if _, err := d.Token(); err != io.EOF || ack.Incarnation != batch.Incarnation {
		return usage.Ack{}, ErrReceipt
	}
	seq, err := strconv.ParseUint(ack.Seq, 10, 64)
	if err != nil || strconv.FormatUint(seq, 10) != ack.Seq || seq < batch.Events[len(batch.Events)-1].Seq {
		return usage.Ack{}, ErrReceipt
	}
	return ack, nil
}

var dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func validOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || origin != "https://"+u.Host || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && ip.Is6() == strings.HasPrefix(u.Host, "[")
	}
	if len(host) > 253 || strings.HasPrefix(u.Host, "[") {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// Accept static keys as loaded by tls.X509KeyPair. In particular a typed
// nil or truncated Ed25519 key can panic inside Signer.Public.
func matchesKey(leaf *x509.Certificate, cert tls.Certificate) bool {
	switch key := cert.PrivateKey.(type) {
	case ed25519.PrivateKey:
		return len(key) == ed25519.PrivateKeySize && key.Public().(ed25519.PublicKey).Equal(leaf.PublicKey)
	case *rsa.PrivateKey:
		return key != nil && key.N != nil && key.D != nil && key.PublicKey.Equal(leaf.PublicKey)
	case *ecdsa.PrivateKey:
		if key == nil {
			return false
		}
		raw := ecdsaPrivateBytes(key)
		if raw == nil || !key.PublicKey.Equal(leaf.PublicKey) {
			return false
		}
		// Check the public key derived from the scalar, not just the embedded point.
		derived, err := ecdsa.ParseRawPrivateKey(key.Curve, raw)
		return err == nil && derived.PublicKey.Equal(leaf.PublicKey)
	default:
		return false
	}
}

// Go 1.26 Bytes can panic on a partially initialized point or scalar.
// Confine recovery to encoding the key and fail closed on either failure.
func ecdsaPrivateBytes(key *ecdsa.PrivateKey) (raw []byte) {
	defer func() {
		if recover() != nil {
			raw = nil
		}
	}()
	raw, err := key.Bytes()
	if err != nil {
		return nil
	}
	return raw
}

func allowsClientAuth(leaf *x509.Certificate) bool {
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return false
	}
	return (len(leaf.ExtKeyUsage) == 0 && len(leaf.UnknownExtKeyUsage) == 0) ||
		slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageAny) || slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth)
}
