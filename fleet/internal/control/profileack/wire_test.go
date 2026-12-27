package profileack_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/profileack"
)

func TestPinnedWireRejections(t *testing.T) {
	for _, variant := range []struct {
		file, name string
		extended   bool
	}{
		{"ce/entitlement.golden.json", "real-profile-ack", false},
		{"cf/wire.golden.json", "extended-allow-ack", true},
	} {
		var bundle struct {
			Cases []struct {
				Name, Wire string
				Reject     []struct {
					Name   string
					Set    map[string]json.RawMessage
					Remove []string
				}
			}
		}
		readFixture(t, variant.file, &bundle)
		cases := 0
		for _, c := range bundle.Cases {
			if c.Name != variant.name {
				continue
			}
			for _, invalid := range c.Reject {
				cases++
				t.Run(c.Name+"/"+invalid.Name, func(t *testing.T) {
					e, _ := evidence(t)
					if !variant.extended {
						e.Negotiation = negotiation(t, baseCase, e.Assignment)
					}
					var body map[string]json.RawMessage
					if err := json.Unmarshal([]byte(c.Wire), &body); err != nil {
						t.Fatal(err)
					}
					for _, key := range invalid.Remove {
						delete(body, key)
					}
					for key, value := range invalid.Set {
						body[key] = value
					}
					wire, err := json.Marshal(body)
					if err != nil {
						t.Fatal(err)
					}
					reject(t, wire, e, profileack.ErrInvalidSyntax)
				})
			}
		}
		if cases == 0 {
			t.Fatalf("missing pinned rejection cases for %s", variant.name)
		}
	}
}

func TestStrictJSON(t *testing.T) {
	const digest = `"runtimeDigest":"fixture-local-runtime-digest"`
	for _, tc := range []struct{ name, before, after string }{
		{"unknown top-level field", digest, digest + `,"token":"fixture-must-not-echo"`},
		{"unknown nested field", `"role":"ROUTE"`, `"role":"ROUTE","credential":"fixture-must-not-echo"`},
		{"unknown descriptor field", `"configRef":`, `"secret":0,"configRef":`},
		{"top-level null", digest, `"runtimeDigest":null`},
		{"null descriptor scope", `"scope":{`, `"scope":null,"other":{`},
		{"null nested role", `"role":"ROUTE"`, `"role":null`},
		{"top-level duplicate same value", digest, digest + `,` + digest},
		{"escaped duplicate", digest, digest + `,"runtimeDiges\u0074":"second"`},
		{"duplicate descriptor", `"profileDescriptor":`, `"profileDescriptor":{},"profileDescriptor":`},
		{"duplicate nested scope", `"role":"ROUTE"`, `"role":"ROUTE","role":"DEFAULT"`},
		{"duplicate nested ref", `"configRef":`, `"configRef":"cf000000-0000-4000-8000-000000000023","configRef":`},
		{"duplicate closure object", `"profileDescriptor":{"configRef":`, `"profileDescriptor":{"scope":{},"configRef":`},
		{"case alias", digest, `"RuntimeDigest":"fixture-local-runtime-digest"`},
		{"wrong value type", `"documentRevision":"18"`, `"documentRevision":18`},
		{"leading zero", `"documentRevision":"18"`, `"documentRevision":"018"`},
		{"negative revision", `"documentRevision":"18"`, `"documentRevision":"-18"`},
		{"uppercase UUID", "ce000000-0000-4000-8000-000000000006", "CE000000-0000-4000-8000-000000000006"},
		{"nil UUID", "ce000000-0000-4000-8000-000000000006", "00000000-0000-0000-0000-000000000000"},
		{"runtime digest missing", digest, `"runtimeDigest":""`},
		{"invalid UTF8", digest, "\"runtimeDigest\":\"\xff\""},
		{"unpaired high surrogate", digest, `"runtimeDigest":"\uD800"`},
		{"unpaired low surrogate", digest, `"runtimeDigest":"\uDC00"`},
		{"invalid surrogate pair", digest, `"runtimeDigest":"\uD800\u00ff"`},
		{"invalid escape", digest, `"runtimeDigest":"\u00fg"`},
		{"raw control", digest, "\"runtimeDigest\":\"\x01\""},
		{"no timestamp offset alias", "2026-12-24T11:00:00Z", "2026-12-24T11:00:00+00:00"},
		{"invalid calendar date", "2026-12-24T11:00:00Z", "2026-11-31T11:00:00Z"},
		{"precision cannot be truncated", "2026-12-24T11:00:00Z", "2026-12-24T11:00:00.0000000001Z"},
		{"comma is not a UTC decimal point", "2026-12-24T11:00:00Z", "2026-12-24T11:00:00,1Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := evidence(t)
			reject(t, replace(t, ackFor(t, true), tc.before, tc.after), e, profileack.ErrInvalidSyntax)
		})
	}
	t.Run("non-object, invalid or multiple JSON values", func(t *testing.T) {
		e, _ := evidence(t)
		canonical := ackFor(t, true)
		for _, wire := range [][]byte{
			nil, []byte(`null`), []byte(`[]`), []byte(`{}`), []byte(`{"x":}`), []byte(`{"x":"\u`),
			canonical[:len(canonical)-1], append(append([]byte(nil), canonical...), []byte(` {}`)...),
			append(append([]byte(nil), canonical...), []byte(` trailing`)...),
		} {
			reject(t, wire, e, profileack.ErrInvalidSyntax)
		}
	})
}

func TestAcceptPreservesExactEvidence(t *testing.T) {
	e, want := evidence(t)
	const large = "184467440737095516160"
	// Independent fake runtime for this outcome; its instant is equivalent to
	// the wire timestamp even though the location differs.
	e.LocalOutcome.Fence.DesiredRevision = large
	e.LocalOutcome.RuntimeDigest = "😀\ufffd\\uD800"
	e.LocalOutcome.VerifiedAt = time.Date(2026, 12, 24, 12, 0, 0, 123456789, time.FixedZone("fixture-UTC+1", 3600))
	w := ackFor(t, true)
	w = replace(t, w, `"runtimeDigest":"fixture-local-runtime-digest"`, `"runtimeDiges\u0074":"\ud83d\ude00\ufffd\\uD800"`)
	w = replace(t, w, "2026-12-24T11:00:00Z", "2026-12-24T11:00:00.123456789Z")
	w = replace(t, w, `"desiredRevision":"21"`, `"desiredRevision":"`+large+`"`)
	changeIssued(&e, func(i *profileack.IssuedOperation) { i.Fence.DesiredRevision = large })
	e.Current.Fence.DesiredRevision = large
	b := e.Bindings[want.ConfigRef]
	b.Fence.DesiredRevision = large
	e.Bindings[want.ConfigRef] = b
	want.Fence.DesiredRevision = large
	want.RuntimeDigest = "😀\ufffd\\uD800"
	want.VerifiedAt = want.VerifiedAt.Add(123456789 * time.Nanosecond)
	w = append(append([]byte(" \n"), w...), ' ', '\n')
	got, err := profileack.Accept(w, e)
	if err != nil || got == nil || *got != want {
		t.Fatalf("opaque outcome or canonical revision did not survive acceptance: %v", err)
	}
}
