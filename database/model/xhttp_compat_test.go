package model

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet/splithttp"
)

func TestXHTTPCompatGenInboundConfig(t *testing.T) {
	const legacy = `"sessionPlacement":"header","sessionKey":"X-Fixture"`
	const current = `"sessionIDPlacement":"header","sessionIDKey":"X-Fixture"`
	const doubles = legacy + `,` + current
	const outer = `"path":"/outer","host":"fixture.invalid","mode":"packet-up"`
	for _, tc := range []struct {
		name, original, projected, placement, key string
	}{
		{"absent", `{` + outer + `}`, "", "path", ""},
		{"empty-only", `{"sessionPlacement":"","sessionKey":"","sessionIDPlacement":"","sessionIDKey":""}`, "", "path", ""},
		{"legacy", `{` + outer + `,` + legacy + `,"other":9007199254740993}`, `{` + outer + `,` + doubles + `,"other":9007199254740993}`, "header", "X-Fixture"},
		{"current-only", `{` + current + `}`, "", "header", "X-Fixture"},
		{"current-with-empty-legacy", `{` + current + `,"sessionPlacement":"","sessionKey":""}`, "", "header", "X-Fixture"},
		{"fill-empty-current", `{` + legacy + `,"sessionIDPlacement":"","sessionIDKey":""}`, `{` + doubles + `}`, "header", "X-Fixture"},
		{"matching", `{` + doubles + `}`, "", "header", "X-Fixture"},
		{"mixed-spellings", `{"sessionPlacement":"header","sessionIDKey":"X-Fixture"}`, `{"sessionPlacement":"header","sessionIDPlacement":"header","sessionIDKey":"X-Fixture"}`, "header", "X-Fixture"},
		{"placement-only", `{"sessionPlacement":"header"}`, `{"sessionPlacement":"header","sessionIDPlacement":"header"}`, "header", "X-Session"},
		{"key-only", `{"sessionKey":"X-Fixture"}`, `{"sessionKey":"X-Fixture","sessionIDKey":"X-Fixture"}`, "path", "X-Fixture"},
		{"explicit-path", `{"sessionPlacement":"path"}`, `{"sessionPlacement":"path","sessionIDPlacement":"path"}`, "path", ""},
		{"placement-conflict-with-missing-key", `{"sessionPlacement":"path","sessionIDPlacement":"header","sessionKey":"X-Fixture"}`, "", "header", "X-Session"},
		{"key-conflict-with-missing-placement", `{"sessionPlacement":"header","sessionKey":"X-Left","sessionIDKey":"X-Right"}`, "", "path", "X-Right"},
		{"null-disables-group", `{"sessionPlacement":"header","sessionKey":null}`, "", "path", ""},
		{"typed-invalid-group", `{"sessionPlacement":"header","sessionKey":17}`, "", "", ""},
		{"no-guess-from-noncanonical-name", `{"SessionPlacement":"header"}`, "", "path", ""},
		{"no-shadowing-case-variant", `{"sessionPlacement":"header","SessionIDPlacement":"query","sessionKey":"X-Fixture"}`, "", "query", "x_session"},
		{"duplicate-effective-name", `{"sessionPlacement":"query","sessionPlacement":"header","sessionKey":"X-Fixture"}`, "", "path", ""},
		{"empty-extra", `{` + legacy + `,"extra":{}}`, "", "path", ""},
		{"null-extra", `{` + legacy + `,"extra":null}`, "", "path", ""},
		{"invalid-extra", `{` + legacy + `,"extra":[{}]}`, "", "", ""},
		{"do-not-recurse", `{` + legacy + `,"extra":{"extra":{` + legacy + `}}}`, "", "path", ""},
		{"duplicate-extra", `{"extra":{` + legacy + `},"extra":{` + legacy + `}}`, "", "path", ""},
		{"extra-only", `{` + outer + `,"extra":{` + legacy + `,"path":"/not-effective","host":"ignored.invalid","mode":"stream-one","other":9007199254740993}}`, `{` + outer + `,"extra":{` + doubles + `,"path":"/not-effective","host":"ignored.invalid","mode":"stream-one","other":9007199254740993}}`, "header", "X-Fixture"},
		{"inner-wins-over-conflicting-outer", `{` + outer + `,"sessionPlacement":"query","sessionIDPlacement":"cookie","extra":{` + legacy + `}}`, `{` + outer + `,"sessionPlacement":"query","sessionIDPlacement":"cookie","extra":{` + doubles + `}}`, "header", "X-Fixture"},
		{"inner-current-do-not-use-outer-legacy", `{` + legacy + `,"extra":{"sessionIDPlacement":"query"}}`, "", "query", "x_session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = ` { "network":"xhttp", "bystander":9007199254740995, "xhttpSettings":`
			original := prefix + tc.original + ` } `
			inbound := &Inbound{StreamSettings: original}
			got := inbound.GenXrayInboundConfig().StreamSettings
			if tc.placement != "" {
				var stream conf.StreamConfig
				if err := json.Unmarshal(got, &stream); err != nil || stream.XHTTPSettings == nil {
					t.Fatalf("synthetic XHTTP stream missing or invalid: %v", err)
				}
				built, err := stream.XHTTPSettings.Build()
				if err != nil {
					t.Fatalf("pinned XHTTP Build: %v", err)
				}
				xhttp := built.(*splithttp.Config)
				if xhttp.SessionIDPlacement != tc.placement || xhttp.SessionIDKey != tc.key {
					t.Errorf("pinned reader session = (%q, %q); want (%q, %q)", xhttp.SessionIDPlacement, xhttp.SessionIDKey, tc.placement, tc.key)
				}
				if strings.Contains(tc.original, `"path":"/outer"`) && (xhttp.Path != "/outer" || xhttp.Host != "fixture.invalid" || xhttp.Mode != "packet-up") {
					t.Error("extra changed path, host or mode")
				}
			}
			if tc.projected == "" {
				if string(got) != original {
					t.Error("input not requiring projection must pass through byte for byte")
				}
			} else {
				want := prefix + tc.projected + ` } `
				if !bytes.Equal(canonicalXHTTPFixture(t, got), canonicalXHTTPFixture(t, []byte(want))) {
					t.Errorf("runtime keys or unrelated values differ: %s; want %s", got, want)
				}
			}
			if inbound.StreamSettings != original {
				t.Fatal("projection changed the model")
			}
			if next := (&Inbound{StreamSettings: string(got)}).GenXrayInboundConfig().StreamSettings; !bytes.Equal(next, got) {
				t.Fatal("projecting the runtime stream a second time changed it")
			}
			snapshot := bytes.Clone(got)
			got[0] = '!'
			if next := inbound.GenXrayInboundConfig().StreamSettings; !bytes.Equal(next, snapshot) {
				t.Fatal("runtime projection shares mutable JSON with model or another call")
			}
		})
	}
}

func TestXHTTPCompatGenInboundNonTargets(t *testing.T) {
	const cfg = `{"sessionPlacement":"header","sessionKey":"X-Fixture"}`
	for _, tc := range []struct{ name, raw string }{
		{"none", ""}, {"null", `null`}, {"malformed", `{"network":"xhttp"`},
		{"network-missing", `{"xhttpSettings":` + cfg + `}`},
		{"network-case", `{"network":"XHTTP","xhttpSettings":` + cfg + `}`},
		{"inactive-xhttp", `{"network":"ws","xhttpSettings":` + cfg + `}`},
		{"overridden-network", `{"network":"xhttp","method":"raw","xhttpSettings":` + cfg + `}`},
		{"noncanonical-override", `{"network":"xhttp","Method":"raw","xhttpSettings":` + cfg + `}`},
		{"duplicate-method", `{"network":"xhttp","method":"raw","method":"xhttp","xhttpSettings":` + cfg + `}`},
		{"alternative-container", `{"network":"xhttp","splithttpSettings":` + cfg + `}`},
		{"noncanonical-container", `{"network":"xhttp","XhttpSettings":` + cfg + `}`},
		{"duplicate-network", `{"network":"raw","network":"xhttp","xhttpSettings":` + cfg + `}`},
		{"duplicate-container", `{"network":"xhttp","xhttpSettings":{},"xhttpSettings":` + cfg + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := &Inbound{StreamSettings: tc.raw}
			if got := i.GenXrayInboundConfig().StreamSettings; string(got) != tc.raw {
				t.Fatal("non-target or ambiguous stream was rewritten")
			}
		})
	}
}

func canonicalXHTTPFixture(t *testing.T, data []byte) []byte {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var value any
	if err := d.Decode(&value); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestXHTTPCompatGenInboundPlacementGuard(t *testing.T) {
	for _, tc := range []struct {
		name, options, placement, key string
		badCurrent, adapted           bool
	}{
		{"unsupported-old-alone", `{"sessionPlacement":"HEADER"}`, "path", "", false, false},
		{"unsupported-old-with-key", `{"sessionPlacement":"HEADER","sessionKey":"X-Review"}`, "path", "", false, false},
		{"unsupported-old-in-extra", `{"extra":{"sessionPlacement":" header","sessionKey":"X-Review"}}`, "path", "", false, false},
		{"unsupported-current-with-legacy-key", `{"sessionIDPlacement":"HEADER","sessionKey":"X-Review"}`, "", "", true, false},
		{"valid-old-in-extra", `{"extra":{"sessionPlacement":"cookie","sessionKey":"review_cookie"}}`, "cookie", "review_cookie", false, true},
		{"conflict-control", `{"sessionPlacement":"path","sessionIDPlacement":"header","sessionKey":"X-Review"}`, "header", "X-Session", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := ` {"network":"xhttp","xhttpSettings":` + tc.options + `} `
			inbound := &Inbound{StreamSettings: raw}
			got := inbound.GenXrayInboundConfig().StreamSettings
			if !tc.adapted && string(got) != raw {
				t.Error("an unsupported or conflicting session group was not preserved verbatim")
			}
			if !tc.adapted {
				_, before, err := buildReviewedXHTTPModelStream(t, []byte(raw))
				if tc.badCurrent {
					if err == nil || !strings.Contains(err.Error(), "unsupported session placement") {
						t.Fatalf("fixture's unmodified current placement should be rejected: %v", err)
					}
				} else if err != nil || before.SessionIDPlacement != tc.placement || before.SessionIDKey != tc.key {
					t.Fatalf("fixture's unmodified stream disagrees with the pinned reader: %v", err)
				}
			}
			_, built, err := buildReviewedXHTTPModelStream(t, got)
			if tc.badCurrent {
				if err == nil || !strings.Contains(err.Error(), "unsupported session placement") {
					t.Fatalf("current placement must not be repaired: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("pinned XHTTP Build rejected the projected stream: %v", err)
			}
			if built.SessionIDPlacement != tc.placement || built.SessionIDKey != tc.key {
				t.Errorf("pinned session = (%q, %q); want (%q, %q)", built.SessionIDPlacement, built.SessionIDKey, tc.placement, tc.key)
			}
		})
	}
}

func TestXHTTPCompatGenInboundEquivalentMethod(t *testing.T) {
	for _, tc := range []struct {
		name, selector, protocol string
		project                  bool
	}{
		{"splithttp", `"method":"splithttp"`, "xhttp", true},
		{"mixed-case-xhttp", `"method":"XhTtP"`, "xhttp", true},
		{"canonical-control", `"method":"xhttp"`, "xhttp", true},
		{"raw-override-control", `"method":"raw"`, "raw", false},
		{"noncanonical-selector-control", `"Method":"splithttp"`, "xhttp", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = `{"network":"xhttp","xhttpSettings":{"sessionPlacement":"header","sessionKey":"X-Review"},`
			raw := prefix + tc.selector + `}`
			before, _, err := buildReviewedXHTTPModelStream(t, []byte(raw))
			if err != nil || before != tc.protocol {
				t.Fatalf("fixture does not select %s with the pinned reader: %v", tc.protocol, err)
			}
			inbound := &Inbound{StreamSettings: raw}
			got := inbound.GenXrayInboundConfig().StreamSettings
			protocol, built, err := buildReviewedXHTTPModelStream(t, got)
			if err != nil || protocol != before || !strings.Contains(string(got), tc.selector) {
				t.Fatalf("effective selector or original spelling changed: protocol=%q err=%v", protocol, err)
			}
			if tc.project {
				if built.SessionIDPlacement != "header" || built.SessionIDKey != "X-Review" {
					t.Errorf("pinned equivalent method kept defaults: (%q, %q)", built.SessionIDPlacement, built.SessionIDKey)
				}
			} else if string(got) != raw || built.SessionIDPlacement != "path" || built.SessionIDKey != "" {
				t.Error("projection reached a non-target selector")
			}
		})
	}
}

func buildReviewedXHTTPModelStream(t *testing.T, raw []byte) (string, *splithttp.Config, error) {
	t.Helper()
	var input conf.StreamConfig
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatalf("invalid model stream: %v", err)
	}
	// StreamConfig.Build both resolves method/network and builds SplitHTTPConfig.
	built, err := input.Build()
	if err != nil {
		return "", nil, err
	}
	for _, transport := range built.TransportSettings {
		if transport.ProtocolName == "xhttp" {
			message, err := transport.Settings.GetInstance()
			if err != nil {
				t.Fatal(err)
			}
			return built.ProtocolName, message.(*splithttp.Config), nil
		}
	}
	t.Fatal("missing typed XHTTP transport")
	return "", nil, nil
}
