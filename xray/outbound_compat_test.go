package xray

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/xtls/xray-core/infra/conf"
)

func TestFlatLegacyOutboundCompat(t *testing.T) {
	for _, tc := range []struct{ name, protocol, legacy, flat string }{
		{"vmess", "VMess",
			`{"VNext":[{"address":"proxy.example","port":443,"users":[{"id":"00000000-0000-4000-8000-000000000001","security":"auto","experiments":"fixture-experiment","level":5,"email":"user@example.invalid","userExtra":9007199254740993}],"endpointExtra":1e+02}],"multiplex":{},"settingsExtra":9007199254740995}`,
			`{"address":"proxy.example","port":443,"id":"00000000-0000-4000-8000-000000000001","security":"auto","experiments":"fixture-experiment","level":5,"email":"user@example.invalid","userExtra":9007199254740993,"endpointExtra":1e+02,"multiplex":{},"settingsExtra":9007199254740995}`},
		{"vless", "vless",
			`{"vnext":[{"address":"192.0.2.1","port":443,"users":[{"id":"00000000-0000-4000-8000-000000000002","flow":"xtls-rprx-vision","encryption":"none","level":7,"email":"user@example.invalid","testpre":9,"testseed":[900,500,900,256]}]}]}`,
			`{"address":"192.0.2.1","port":443,"id":"00000000-0000-4000-8000-000000000002","flow":"xtls-rprx-vision","encryption":"none","level":7,"email":"user@example.invalid","testpre":9,"testseed":[900,500,900,256]}`},
		{"trojan", "trojan",
			`{"servers":[{"address":"192.0.2.1","port":443,"password":"fixture-password","flow":"","level":9,"email":"user@example.invalid"}]}`,
			`{"address":"192.0.2.1","port":443,"password":"fixture-password","flow":"","level":9,"email":"user@example.invalid"}`},
		{"shadowsocks", "shadowsocks",
			`{"servers":[{"address":"192.0.2.1","port":443,"method":"aes-128-gcm","password":"fixture-password","level":10,"email":"user@example.invalid","uot":true,"UoTVersion":2}]}`,
			`{"address":"192.0.2.1","port":443,"method":"aes-128-gcm","password":"fixture-password","level":10,"email":"user@example.invalid","uot":true,"UoTVersion":2}`}, // pre-2022 ciphers ignored UoT
		{"shadowsocks2022-inactive-uot", "shadowsocks",
			`{"servers":[{"address":"192.0.2.1","port":443,"method":"2022-blake3-aes-128-gcm","password":"AAAAAAAAAAAAAAAAAAAAAA==","uot":false,"UoTVersion":2}]}`,
			`{"address":"192.0.2.1","port":443,"method":"2022-blake3-aes-128-gcm","password":"AAAAAAAAAAAAAAAAAAAAAA==","uot":false,"UoTVersion":2}`},
		{"socks-no-auth", "socks",
			`{"servers":[{"address":"192.0.2.1","port":1080}]}`,
			`{"address":"192.0.2.1","port":1080}`},
		{"socks-with-auth", "socks",
			`{"servers":[{"address":"192.0.2.1","port":1080,"users":[{"user":"fixture-user","pass":"fixture-password","level":7,"email":"user@example.invalid"}]}]}`,
			`{"address":"192.0.2.1","port":1080,"user":"fixture-user","pass":"fixture-password","level":7,"email":"user@example.invalid"}`},
		{"http-no-auth", "http",
			`{"servers":[{"address":"192.0.2.1","port":8080,"users":[]}],"headers":{"X-Fixture":"fixture-header"}}`,
			`{"address":"192.0.2.1","port":8080,"headers":{"X-Fixture":"fixture-header"}}`},
		{"http-with-auth", "http",
			`{"servers":[{"address":"192.0.2.1","port":8080,"users":[{"user":"fixture-user","pass":"fixture-password","level":7,"email":"user@example.invalid"}]}],"headers":{"X-Fixture":"fixture-header"}}`,
			`{"address":"192.0.2.1","port":8080,"user":"fixture-user","pass":"fixture-password","level":7,"email":"user@example.invalid","headers":{"X-Fixture":"fixture-header"}}`},
		{"http-null-users", "http",
			`{"servers":[{"address":"192.0.2.1","port":8080,"users":null}]}`,
			`{"address":"192.0.2.1","port":8080}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = `{"tag":"fixture-tag","streamSettings":{"network":"raw","security":"tls","tlsSettings":{"serverName":"proxy.example.invalid"}},"mux":{"enabled":false},"sendThrough":"192.0.2.2","protocol":`
			entry := prefix + `"` + tc.protocol + `","settings":`
			out, err := FlatOutboundSettings([]byte(`[` + entry + tc.legacy + `}]`))
			if err != nil {
				t.Fatal(err)
			}
			assertOutboundCompatJSON(t, out, []byte(`[`+entry+tc.flat+`}]`))

			var pinned []conf.OutboundDetourConfig
			if err := json.Unmarshal(out, &pinned); err != nil {
				t.Fatal(err)
			}
			if _, err := pinned[0].Build(); err != nil {
				t.Fatalf("pinned reader refused projected outbound: %v", err)
			}
		})
	}
}

func TestUnchangedOutboundCompat(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []byte
	}{
		{"nil", nil}, {"empty", []byte{}}, {"null", []byte(` null `)}, {"empty-array", []byte(` [ ] `)},
		{"flat-and-unknown", []byte(`[ {"protocol":"vless","settings":{"address":"proxy.example","port":443}}, {"protocol":"future","settings":{"vnext":null, "number":9007199254740993}}, null ]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := FlatOutboundSettings(tc.in)
			if err != nil || !bytes.Equal(out, tc.in) || (out == nil) != (tc.in == nil) {
				t.Fatalf("unchanged input was not passed through: %s (%v)", out, err)
			}
			if len(out) > 0 {
				first := tc.in[0]
				out[0] = '!'
				if tc.in[0] != first {
					t.Fatal("output aliases caller's bytes")
				}
			}
		})
	}
}

func TestMixedListOutboundCompat(t *testing.T) {
	const flat = `{"protocol":"trojan", "tag":"flat", "settings":{"port":443,"address":"192.0.2.1","password":"fixture-password","extra":9007199254740993}}`
	const unknown = `{"protocol":"future", "tag":"unknown", "settings":{"servers":null,"n":9007199254740995}}`
	const legacy = `{"protocol":"socks","tag":"old","settings":{"servers":[{"address":"192.0.2.1","port":1080}]}}`
	const want = `[{"protocol":"socks","tag":"old","settings":{"address":"192.0.2.1","port":1080}},` + flat + `,` + unknown + `]`
	const original = `[` + legacy + `,` + flat + `,` + unknown + `]`
	in := []byte(original)
	out, err := FlatOutboundSettings(in)
	if err != nil {
		t.Fatal(err)
	}
	assertOutboundCompatJSON(t, out, []byte(want))
	if !bytes.Contains(out, []byte(flat)) || !bytes.Contains(out, []byte(unknown)) {
		t.Fatal("unchanged entries in a mixed list were rewritten")
	}
	twice, err := FlatOutboundSettings(out)
	if err != nil || !bytes.Equal(out, twice) || string(in) != original {
		t.Fatalf("not idempotent or input mutated: %v", err)
	}
	snapshot := bytes.Clone(out)
	twice[0] = '!'
	if !bytes.Equal(out, snapshot) {
		t.Fatal("second result aliases a previous result")
	}
}

func TestRejectOutboundCompat(t *testing.T) {
	const ok = `{"protocol":"socks","settings":{"servers":[{"address":"192.0.2.1","port":1080}]}}`
	for _, tc := range []struct{ name, protocol, settings, diagnostic string }{
		{"null-list", "vless", `{"vnext":null}`, "one endpoint"},
		{"object-list", "shadowsocks", `{"servers":{"password":"fixture-private"}}`, "one endpoint"},
		{"empty-list", "trojan", `{"servers":[]}`, "one endpoint"},
		{"two-endpoints", "socks", `{"servers":[{"address":"192.0.2.1"},{"address":"192.0.2.2"}]}`, "one endpoint"},
		{"non-object-endpoint", "socks", `{"servers":[null]}`, "object"},
		{"missing-address", "trojan", `{"servers":[{"port":443,"password":"fixture-private"}]}`, "address"},
		{"mixed-endpoints", "vless", `{"servers":[],"vnext":[{"address":"192.0.2.1","users":[{}]}]}`, "mix"},
		{"required-user", "vmess", `{"vnext":[{"address":"192.0.2.1"}]}`, "one user"},
		{"two-users", "http", `{"servers":[{"address":"192.0.2.1","users":[{"user":"fixture-private"},{"user":"second-user"}]}]}`, "one user"},
		{"object-users", "socks", `{"servers":[{"address":"192.0.2.1","users":{"user":"fixture-private"}}]}`, "array"},
		{"non-object-user", "vless", `{"vnext":[{"address":"192.0.2.1","users":["fixture-private"]}]}`, "object"},
		{"mixed-address", "trojan", `{"Address":"192.0.2.1","servers":[{"address":"192.0.2.1","password":"fixture-private"}]}`, "mix"},
		{"mixed-auth", "http", `{"pass":"fixture-private","servers":[{"address":"192.0.2.1","users":[{"user":"fixture-user"}]}]}`, "mix"},
		{"user-target-collision", "vless", `{"vnext":[{"address":"192.0.2.1","users":[{"address":"192.0.2.2"}]}]}`, "mix"},
		{"sibling-collision", "trojan", `{"extra":"fixture-private","servers":[{"address":"192.0.2.1","Extra":3}]}`, "collid"},
		{"duplicate", "trojan", `{"servers":[{"address":"192.0.2.1","password":"fixture-private","password":"second-password"}]}`, "duplicate"},
		{"missing-auth-username", "http", `{"servers":[{"address":"192.0.2.1","users":[{"pass":"fixture-private"}]}]}`, "username"},
		{"active-uot", "shadowsocks", `{"servers":[{"address":"192.0.2.1","method":"2022-blake3-aes-128-gcm","password":"fixture-private","uot":true}]}`, "UoT"},
		{"active-uot-flat", "shadowsocks", `{"address":"192.0.2.1","method":"2022-blake3-aes-256-gcm","password":"fixture-private","UoT":true}`, "UoT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := `[` + ok + `,{"tag":"fixture-private","protocol":"` + tc.protocol + `","settings":` + tc.settings + `}]`
			in := []byte(original)
			out, err := FlatOutboundSettings(in)
			if out != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) || !strings.Contains(err.Error(), "outbounds[1]") {
				t.Fatalf("want no projection and an indexed %q error, got result=%t err=%v", tc.diagnostic, out != nil, err)
			}
			if strings.Contains(err.Error(), "fixture-private") || strings.Contains(err.Error(), "192.0.2.1") || string(in) != original {
				t.Fatalf("diagnostic exposed input or input was mutated: %v", err)
			}
		})
	}
	t.Run("non-array", func(t *testing.T) {
		if out, err := FlatOutboundSettings([]byte(`{"fixture-private":7}`)); out != nil || err == nil || strings.Contains(err.Error(), "fixture-private") {
			t.Fatalf("want a redacted array error, got result=%t err=%v", out != nil, err)
		}
	})
}

func TestTransportPolicyOutboundCompat(t *testing.T) {
	const id = `"id":"00000000-0000-4000-8000-000000000001"`
	const noEncryption = id + `,"encryption":"none"`
	const tls = `,"streamSettings":{"security":"tls"}`
	const syntheticPublicKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	const nativeEncryption = id + `,"encryption":"mlkem768x25519plus.native.1rtt.` + syntheticPublicKey + `"`
	const reality = `,"streamSettings":{"network":"raw","security":"REALITY","realitySettings":{"fingerprint":"chrome","serverName":"panel.example.com","publicKey":"` + syntheticPublicKey + `"}}`
	const envEndpoint = "env:S01_COMPAT_FIXTURE_ENDPOINT"
	t.Setenv("S01_COMPAT_FIXTURE_ENDPOINT", "127.0.0.1")
	for _, tc := range []struct {
		name, protocol, address, details, stream, refusal string
		checkCore                                         bool
	}{
		{"link-local", "vless", "169.254.1.2", noEncryption, "", "", true},
		{"unique-local-ipv6", "vless", "[fd00::7]", noEncryption, "", "", true},
		{"shared-address-is-not-private", "vless", "100.64.0.2", noEncryption, "", "requires TLS", true},
		{"mapped-loopback", "vless", "[::ffff:127.0.0.2]", noEncryption, "", "", true},
		{"reserved-domain", "vless", "fixture.invalid", noEncryption, "", "", true},
		{"reality", "VLESS", "panel.example.com", noEncryption, reality, "", true},
		{"vless-native-protection", "vless", "panel.example.com", nativeEncryption, "", "", true},
		{"not-protected-by-arbitrary-encryption", "vless", "panel.example.com", id + `,"encryption":"unrecognized-fixture-value"`, "", "encryption", true},
		{"environment-plaintext-undecidable", "vless", envEndpoint, noEncryption, "", "environment", false},
		{"environment-tls", "vless", envEndpoint, noEncryption, tls, "", false},
		{"environment-native-protection", "vless", envEndpoint, nativeEncryption, "", "", false},
		{"only-known-selectors-protect", "vless", "panel.example.com", noEncryption, `,"streamSettings":{"security":"unrecognized-fixture-value"}`, "security", true},
		{"tls-file-settings-are-not-opened", "vless", "panel.example.com", noEncryption, `,"streamSettings":{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"not-opened.pem"}]}}`, "", false},
		{"unrelated-protocol", "future", "panel.example.com", `"extra":9007199254740993`, `,"streamSettings":{"security":{}}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := `{"tag":"fixture-tag","protocol":"` + tc.protocol + `","settings":{"address":"` + tc.address + `","port":2443,` + tc.details + `}` + tc.stream + `}`
			in := []byte(`[` + entry + `]`)
			if tc.checkCore {
				var pinned conf.OutboundDetourConfig
				if err := json.Unmarshal([]byte(entry), &pinned); err != nil {
					t.Fatal(err)
				}
				if _, err := pinned.Build(); (err != nil) != (tc.refusal != "") {
					t.Fatalf("fixture disagrees with pinned reader: %v", err)
				}
			}
			out, err := RuntimeOutboundSettings(in)
			if tc.refusal == "" {
				if err != nil || !bytes.Equal(out, in) {
					t.Fatalf("admissible outbound was changed or rejected: %v", err)
				}
				return
			}
			if out != nil || err == nil || !strings.Contains(err.Error(), tc.refusal) || !strings.Contains(err.Error(), "outbounds[0]") {
				t.Fatalf("want indexed %q refusal and no config, got config=%t err=%v", tc.refusal, out != nil, err)
			}
			for _, private := range []string{tc.address, "fixture-tag", "unrecognized-fixture-value", "00000000-0000-"} {
				if strings.Contains(err.Error(), private) {
					t.Fatal("transport diagnostic disclosed fixture data")
				}
			}
		})
	}
}

func TestFormatOnlyTransportOutboundCompat(t *testing.T) {
	const plain = `[{"protocol":"trojan","settings":{"servers":[{"address":"panel.example.com","port":2443,"password":"fixture-password"}]}}]`
	const flat = `[{"protocol":"trojan","settings":{"address":"panel.example.com","port":2443,"password":"fixture-password"}}]`
	out, err := FlatOutboundSettings([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	assertOutboundCompatJSON(t, out, []byte(flat))
	if runtime, err := RuntimeOutboundSettings([]byte(plain)); runtime != nil || err == nil {
		t.Fatalf("format-only conversion also admitted plaintext for runtime: %v", err)
	}
}

func reviewOutboundCompatProfiles() []struct{ protocol, legacy, flat string } {
	const id = `"id":"00000000-0000-4000-8000-000000000001"`
	const endpoint = `"address":"192.0.2.1","port":2443`
	const flatEndpoint = `"address":"192.0.2.2","port":2443`
	const password = `"password":"fixture-password"`
	return []struct{ protocol, legacy, flat string }{
		{"vmess", `{"vnext":[{` + endpoint + `,"users":[{` + id + `}]}]}`, `{` + flatEndpoint + `,` + id + `}`},
		{"vless", `{"vnext":[{` + endpoint + `,"users":[{` + id + `,"encryption":"none"}]}]}`, `{` + flatEndpoint + `,` + id + `,"encryption":"none"}`},
		{"trojan", `{"servers":[{` + endpoint + `,` + password + `}]}`, `{` + flatEndpoint + `,` + password + `}`},
		{"shadowsocks", `{"servers":[{` + endpoint + `,` + password + `,"method":"aes-128-gcm"}]}`, `{` + flatEndpoint + `,` + password + `,"method":"aes-128-gcm"}`},
		{"socks", `{"servers":[{` + endpoint + `}]}`, `{` + flatEndpoint + `}`},
		{"http", `{"servers":[{` + endpoint + `}]}`, `{` + flatEndpoint + `}`},
	}
}

func TestSettingsOrderOutboundCompat(t *testing.T) {
	const first = `{"protocol":"socks","settings":{"servers":[{"address":"192.0.2.3","port":1080}]}}`
	for _, p := range reviewOutboundCompatProfiles() {
		for _, order := range []struct{ name, left, right string }{
			{"legacy-first", p.legacy, p.flat}, {"flat-first", p.flat, p.legacy},
		} {
			for _, secondKey := range []string{"settings", "Settings"} {
				t.Run(p.protocol+"/"+order.name+"/"+secondKey, func(t *testing.T) {
					original := `[` + first + `,{"tag":"fixture-tag","protocol":"` + p.protocol + `","settings":` + order.left + `,"` + secondKey + `":` + order.right + `}]`
					in := []byte(original)
					out, err := FlatOutboundSettings(in)
					if out != nil || err == nil || !strings.Contains(err.Error(), "duplicate") || !strings.Contains(err.Error(), "outbounds[1]") {
						t.Fatalf("want indexed duplicate refusal and no partial projection, got config=%t err=%v", out != nil, err)
					}
					if string(in) != original || strings.Contains(err.Error(), "fixture-") || strings.Contains(err.Error(), "192.0.2.") {
						t.Fatal("projection mutated input or leaked fixture data")
					}
				})
			}
		}
	}
	t.Run("unknown-not-validated", func(t *testing.T) {
		var original = []byte(`[{"protocol":"future","settings":{"servers":[]},"Settings":{"extra":9007199254740993}}]`)
		out, err := FlatOutboundSettings(original)
		if err != nil || !bytes.Equal(out, original) {
			t.Fatalf("unrelated protocol should pass unchanged: %v", err)
		}
	})
}

func TestSiblingOptionsOutboundCompat(t *testing.T) {
	const account = `"address":"192.0.2.1","port":443,"id":"00000000-0000-4000-8000-000000000001","encryption":"none"`
	const legacy = `"vnext":[{"address":"192.0.2.1","port":443,"users":[{"id":"00000000-0000-4000-8000-000000000001","encryption":"none"}]}]`
	for _, tc := range []struct{ name, protocol, addition, diagnostic string }{
		{"empty-reverse", "vless", `,"reverse":{}`, "reverse"},
		{"named-reverse", "vless", `,"Reverse":{"tag":"fixture-reverse"}`, "reverse"},
		{"null-reverse", "vless", `,"reverse":null`, ""},
		{"active-tcp-pool", "vmess", `,"multiplex":{"maxInnerConns":4}`, "multiplex"},
		{"active-xudp-pool", "vless", `,"multiplex":{"xudpMaxInnerConns":2}`, "multiplex"},
		{"negative-multiplex", "vmess", `,"multiplex":{"maxInnerConns":-1}`, "multiplex"},
		{"invalid-inert-policy", "vless", `,"multiplex":{"xudpProxyUDP443":"fixture-invalid"}`, "multiplex"},
		{"invalid-multiplex-shape", "vless", `,"multiplex":[]`, "multiplex"},
		{"null-multiplex", "vless", `,"multiplex":null`, ""},
		{"empty-multiplex", "vmess", `,"multiplex":{}`, ""},
		{"inert-multiplex-options", "vless", `,"multiplex":{"maxReuseTimes":17,"xudpProxyUDP443":"allow","extra":9007199254740993}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := `[{"protocol":"` + tc.protocol + `","settings":{`
			in := []byte(prefix + legacy + tc.addition + `}}]`)
			out, err := FlatOutboundSettings(in)
			if tc.diagnostic != "" {
				if out != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) || !strings.Contains(err.Error(), "outbounds[0]") {
					t.Fatalf("want indexed %s refusal, got config=%t err=%v", tc.diagnostic, out != nil, err)
				}
				if strings.Contains(err.Error(), "fixture-") {
					t.Fatal("compatibility diagnostic disclosed fixture data")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertOutboundCompatJSON(t, out, []byte(prefix+account+tc.addition+`}}]`))
		})
	}
	t.Run("genuine-flat", func(t *testing.T) {
		const in = `[{"protocol":"vless","streamSettings":{"security":"tls"},"settings":{` + account + `,"reverse":{"tag":"fixture-reverse"},"multiplex":{"maxInnerConns":4}}}]`
		out, err := RuntimeOutboundSettings([]byte(in))
		if err != nil || string(out) != in {
			t.Fatalf("flat reverse and native multiplex must stay unchanged: %v", err)
		}
		var pinned []conf.OutboundDetourConfig
		if err := json.Unmarshal(out, &pinned); err != nil {
			t.Fatal(err)
		}
		if _, err := pinned[0].Build(); err != nil {
			t.Fatalf("pinned reader refused flat control: %v", err)
		}
	})
}

func TestLegacyMuxPolicyOutboundCompat(t *testing.T) {
	for _, p := range reviewOutboundCompatProfiles() {
		for _, shape := range []struct{ name, settings, mux string }{
			{"legacy", p.legacy, `"mux":{"enabled":true}`},
			{"flat", p.flat, `"Mux":{"Enabled":true,"concurrency":-1,"xudpConcurrency":8}`},
		} {
			t.Run(p.protocol+"/"+shape.name, func(t *testing.T) {
				in := []byte(`[{"tag":"fixture-tag","protocol":"` + p.protocol + `","streamSettings":{"security":"tls"},"settings":` + shape.settings + `,` + shape.mux + `}]`)
				flat, err := FlatOutboundSettings(in)
				if err != nil || !bytes.Contains(flat, []byte(shape.mux)) {
					t.Fatalf("format-only projection must keep legacy mux as data: %v", err)
				}
				out, err := RuntimeOutboundSettings(in)
				if out != nil || err == nil || !strings.Contains(err.Error(), "mux.enabled") || !strings.Contains(err.Error(), "outbounds[0]") || strings.Contains(err.Error(), "fixture-") {
					t.Fatalf("want redacted legacy mux refusal, got config=%t err=%v", out != nil, err)
				}
			})
		}
	}
	for _, tc := range []struct{ name, protocol, mux string }{
		{"absent", "socks", ""}, {"null", "socks", `,"mux":null`}, {"empty", "socks", `,"mux":{}`},
		{"disabled", "socks", `,"mux":{"enabled":false,"concurrency":8,"xudpConcurrency":8}`},
		{"unrelated-protocol", "future", `,"mux":{"enabled":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const target = `,"settings":{"address":"192.0.2.1","port":1080,"metadata":9007199254740993}`
			in := []byte(`[{"protocol":"` + tc.protocol + `"` + target + tc.mux + `}]`)
			out, err := RuntimeOutboundSettings(in)
			if err != nil || !bytes.Equal(out, in) {
				t.Fatalf("inert or unrelated mux must be preserved: %v", err)
			}
		})
	}
}

// Compare JSON with lexical number fidelity (including numbers in unknown fields).
func assertOutboundCompatJSON(t *testing.T, got, want []byte) {
	t.Helper()
	canonical := func(raw []byte) []byte {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatal(err)
		}
		result, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if !bytes.Equal(canonical(got), canonical(want)) {
		t.Fatalf("config projection mismatch:\ngot  %s\nwant %s", got, want)
	}
}
