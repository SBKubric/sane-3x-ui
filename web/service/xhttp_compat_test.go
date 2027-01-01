package service

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/database"
	"github.com/coinman-dev/3ax-ui/v2/database/model"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet/splithttp"
)

func TestXHTTPCompatGetXrayConfig(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "xhttp-compat.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.CloseDB(); err != nil {
			t.Error(err)
		}
	})
	const template = `{"outbounds":[{"tag":"direct","protocol":"freedom"}]}`
	settings := &SettingService{}
	// Use the runtime template setting itself, not the public subscription path.
	if err := settings.setString("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	record := model.Inbound{
		Tag: "fixture-xhttp", Enable: true, Listen: "127.0.0.1", Port: 2443,
		Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`,
	}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}

	const legacy = `"sessionPlacement":"header","sessionKey":"X-Fixture"`
	const ui = `"externalProxy":[{"dest":"fixture.invalid"}],`
	const tls = `"tlsSettings":{"settings":{"ui":true},"serverName":"fixture.invalid"},`
	const reality = `"realitySettings":{"settings":{"ui":true},"show":false},`
	const xhttp = `"network":"xhttp","xhttpSettings":`
	const large = `"scMaxBufferedPosts":9007199254740993`
	for _, tc := range []struct {
		name, raw, placement, key, required, absent, exact string
		buffered                                           int64
	}{
		{"tls-legacy-and-precision", `{` + ui + tls + xhttp + `{` + legacy + `,` + large + `},"bystander":9007199254740995}`, "header", "X-Fixture", `"bystander": 9007199254740995`, "", "", 9007199254740993},
		{"reality-extra", `{` + ui + reality + xhttp + `{"path":"/outer","sessionIDPlacement":"query","extra":{` + legacy + `,` + large + `}}}`, "header", "X-Fixture", `"path": "/outer"`, "", "", 9007199254740993},
		{"extra-null", `{` + ui + xhttp + `{` + legacy + `,"extra":null}}`, "path", "", `"extra": null`, "sessionID", "", 0},
		{"conflict-is-not-partially-repaired", `{` + xhttp + `{"sessionPlacement":"path","sessionIDPlacement":"header","sessionKey":"X-Fixture"}}`, "header", "X-Session", `"sessionKey": "X-Fixture"`, "sessionIDKey", "", 0},
		{"duplicate-options-stay-inert", `{` + ui + xhttp + `{"sessionPlacement":"path","sessionPlacement":"header","sessionKey":"X-Fixture"}}`, "path", "", "", "sessionID", "", 0},
		{"folded-duplicate-preserves-reader-order", `{` + ui + xhttp + `{"\u017fessionIDPlacement":"query","sessionIDPlacement":"header","sessionPlacement":"cookie","sessionKey":"X-Fixture"}}`, "header", "X-Session", "", "sessionIDKey", "", 0},
		{"duplicate-container-stays-inert", `{` + ui + xhttp + `{"path":"/outer"},"xhttpSettings":{` + legacy + `}}`, "path", "", "", "sessionID", "", 0},
		{"no-adaptation-wire-control", `{` + tls + xhttp + `{"sessionIDKey":"X-Fixture","sessionIDPlacement":"header"}}`, "header", "X-Fixture", "", "sessionKey", "{\n  \"network\": \"xhttp\",\n  \"tlsSettings\": {\n    \"serverName\": \"fixture.invalid\"\n  },\n  \"xhttpSettings\": {\n    \"sessionIDKey\": \"X-Fixture\",\n    \"sessionIDPlacement\": \"header\"\n  }\n}", 0},
		{"other-transport-wire-control", `{` + ui + tls + `"network":"ws","wsSettings":{"path":"/socket"},"xhttpSettings":{` + legacy + `}}`, "", "", "", "sessionID", "{\n  \"network\": \"ws\",\n  \"tlsSettings\": {\n    \"serverName\": \"fixture.invalid\"\n  },\n  \"wsSettings\": {\n    \"path\": \"/socket\"\n  },\n  \"xhttpSettings\": {\n    \"sessionKey\": \"X-Fixture\",\n    \"sessionPlacement\": \"header\"\n  }\n}", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Model(&record).UpdateColumn("stream_settings", tc.raw).Error; err != nil {
				t.Fatal(err)
			}
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil || cfg == nil || len(cfg.InboundConfigs) != 1 {
				t.Fatalf("synthetic GetXrayConfig failed: %v", err)
			}
			got := string(cfg.InboundConfigs[0].StreamSettings)
			if tc.placement != "" {
				var stream conf.StreamConfig
				if err := json.Unmarshal([]byte(got), &stream); err != nil || stream.XHTTPSettings == nil {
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
				if xhttp.ScMaxBufferedPosts != tc.buffered {
					t.Errorf("pinned reader changed untouched int64: got %d; want %d", xhttp.ScMaxBufferedPosts, tc.buffered)
				}
			}
			if strings.Contains(got, `"externalProxy"`) || strings.Contains(got, `"settings"`) {
				t.Error("panel-only stream fields reached the runtime config")
			}
			if tc.required != "" && !strings.Contains(got, tc.required) || tc.absent != "" && strings.Contains(got, tc.absent) {
				t.Errorf("runtime projection changed unrelated data or added an unsupported alias: %s", got)
			}
			for _, name := range []string{`"sessionPlacement"`, `"xhttpSettings"`} {
				if n := strings.Count(tc.raw, name); n > 1 && strings.Count(got, name) != n {
					t.Errorf("runtime filtering collapsed ambiguous %s fields before handoff", name)
				}
			}
			if tc.exact != "" && tc.exact != got {
				t.Errorf("stream wire format changed without adaptation: %s", got)
			}
			var stored model.Inbound
			if err := db.First(&stored, record.Id).Error; err != nil || stored.StreamSettings != tc.raw || stored.Settings != record.Settings {
				t.Fatalf("stored inbound changed (error: %v)", err)
			}
			if stored, err := settings.GetXrayConfigTemplate(); err != nil || stored != template {
				t.Fatalf("stored template changed (error: %v)", err)
			}
		})
	}
}

func TestXHTTPCompatGetXrayConfigReviewFindings(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "xhttp-review.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.CloseDB(); err != nil {
			t.Error(err)
		}
	})
	const template = `{"outbounds":[{"tag":"direct","protocol":"freedom"}]}`
	if err := (&SettingService{}).setString("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	record := model.Inbound{
		Tag: "fixture-xhttp-review", Enable: true, Listen: "127.0.0.1", Port: 2443,
		Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`,
	}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}

	const head = `{"network":"xhttp","xhttpSettings":`
	const legacy = `"sessionPlacement":"header","sessionKey":"X-Review"`
	const tls = `"tlsSettings":{"settings":{"ui":true},"serverName":"fixture.invalid"}`
	const reality = `"realitySettings":{"settings":{"ui":true},"show":false}`
	const proxy = `,"externalProxy":[{}],"externalProxy":null`
	for _, tc := range []struct {
		name, raw, protocol, placement, key string
		buffered                            int64
		stock, badCurrent                   bool
		keep                                []string
	}{
		{"placement/unsupported-alone", head + `{"sessionPlacement":"HEADER"}}`, "xhttp", "path", "", 0, true, false, nil},
		{"placement/unsupported-in-extra-with-key", head + `{"extra":{"sessionPlacement":"HEADER","sessionKey":"X-Review"}}}`, "xhttp", "path", "", 0, true, false, nil},
		{"placement/invalid-current-remains-invalid", head + `{"sessionIDPlacement":"HEADER","sessionKey":"X-Review"}}`, "xhttp", "", "", 0, true, true, nil},
		{"method/splithttp", head + `{` + legacy + `},"method":"splithttp"}`, "xhttp", "header", "X-Review", 0, false, false, []string{`"method": "splithttp"`}},
		{"method/mixed-case-xhttp", head + `{` + legacy + `},"method":"XhTtP"}`, "xhttp", "header", "X-Review", 0, false, false, []string{`"method": "XhTtP"`}},
		{"method/different-override-control", head + `{` + legacy + `},"method":"raw"}`, "raw", "path", "", 0, true, false, nil},
		{"numbers/stock-decimal", head + `{"scMaxBufferedPosts":1.0}}`, "xhttp", "path", "", 1, true, false, nil},
		{"numbers/stock-exponent", head + `{"scMaxBufferedPosts":1e0,"metadata":0.50}}`, "xhttp", "path", "", 1, true, false, nil},
		{"numbers/projected-decimal-and-large-integer", head + `{"extra":{` + legacy + `,"scMaxBufferedPosts":1.0,"metadata":9007199254740993}},"bystander":9007199254740995}`, "xhttp", "header", "X-Review", 1, false, false, []string{`"metadata": 9007199254740993`, `"bystander": 9007199254740995`}},
		{"numbers/large-exponent-and-precise-fraction-control", head + `{"metadata":1e1000000,"precise":0.100000000000000001,"text":"1.0"}}`, "xhttp", "path", "", 0, false, false, []string{`"metadata": 1e1000000`, `"precise": 0.100000000000000001`, `"text": "1.0"`}},
		{"ui/tls-last-null", head + `{},` + tls + `,"tlsSettings":null` + proxy + `}`, "xhttp", "path", "", 0, true, false, nil},
		{"ui/tls-last-object", head + `{},"tlsSettings":null,` + tls + proxy + `}`, "xhttp", "path", "", 0, true, false, nil},
		{"ui/reality-last-null", head + `{},` + reality + `,"realitySettings":null` + proxy + `}`, "xhttp", "path", "", 0, true, false, nil},
		{"ui/reality-last-object", head + `{},"realitySettings":null,` + reality + proxy + `}`, "xhttp", "path", "", 0, true, false, nil},
		{"ui/keep-original-tls-priority", head + `{},"tlsSettings":null,` + tls + `,` + reality + proxy + `}`, "xhttp", "path", "", 0, true, false, []string{`"settings": {`}},
		{"ui/external-proxy-control", head + `{}` + proxy + `}`, "xhttp", "path", "", 0, true, false, nil},
		{"ui/ambiguous-session-still-preserves-semantics", head + `{"sessionPlacement":"query","sessionPlacement":"header","sessionKey":"X-Review","scMaxBufferedPosts":1e0},` + tls + `,"tlsSettings":null` + proxy + `}`, "xhttp", "path", "", 1, false, false, []string{`"sessionPlacement": "query"`, `"sessionPlacement": "header"`, `"tlsSettings": null`}},
		{"ui/duplicate-container-with-duplicate-reality", head + `{"path":"/review"},"xhttpSettings":{"sessionPlacement":"header"},` + reality + `,"realitySettings":null` + proxy + `}`, "xhttp", "path", "", 0, false, false, []string{`"path": "/review"`, `"realitySettings": null`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Model(&record).UpdateColumn("stream_settings", tc.raw).Error; err != nil {
				t.Fatal(err)
			}
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil || cfg == nil || len(cfg.InboundConfigs) != 1 {
				t.Fatalf("synthetic GetXrayConfig failed: %v", err)
			}
			got := cfg.InboundConfigs[0].StreamSettings
			if tc.stock {
				want := previousXHTTPStreamWire(t, tc.raw)
				if string(got) != string(want) {
					t.Errorf("stream wire differs from the pre-V1 map filter: got %s; want %s", got, want)
				}
				assertReviewedXHTTPReader(t, want, tc.protocol, tc.placement, tc.key, tc.buffered, tc.badCurrent)
			}
			assertReviewedXHTTPReader(t, got, tc.protocol, tc.placement, tc.key, tc.buffered, tc.badCurrent)
			for _, fragment := range tc.keep {
				if !strings.Contains(string(got), fragment) {
					t.Errorf("expected to retain %s", fragment)
				}
			}
			if strings.Count(string(got), `"tlsSettings"`) > 1 || strings.Count(string(got), `"realitySettings"`) > 1 || strings.Contains(string(got), `"externalProxy"`) {
				t.Error("ordinary UI duplicate or proxy fields were retained")
			}
			if strings.HasPrefix(tc.name, "ui/") {
				if strings.Count(string(got), `"xhttpSettings"`) != strings.Count(tc.raw, `"xhttpSettings"`) || strings.Contains(string(got), `"sessionIDPlacement"`) || strings.Contains(string(got), `"sessionIDKey"`) {
					t.Error("UI filtering collapsed potentially ambiguous XHTTP or created new aliases")
				}
			}
			var stored model.Inbound
			if err := db.First(&stored, record.Id).Error; err != nil || stored.StreamSettings != tc.raw || stored.Settings != record.Settings {
				t.Fatalf("stored inbound changed (error: %v)", err)
			}
		})
	}
}

// Snapshot the original stream-map pipeline using the fixture, independent of
// both the compatibility adapter and the coordinator's controls.
func previousXHTTPStreamWire(t *testing.T, original string) []byte {
	t.Helper()
	var stream map[string]any
	if err := json.Unmarshal([]byte(original), &stream); err != nil {
		t.Fatal(err)
	}
	if tls, ok := stream["tlsSettings"].(map[string]any); ok {
		delete(tls, "settings")
	} else if reality, ok := stream["realitySettings"].(map[string]any); ok {
		delete(reality, "settings")
	}
	delete(stream, "externalProxy")
	raw, err := json.MarshalIndent(stream, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertReviewedXHTTPReader(t *testing.T, raw []byte, protocol, placement, key string, buffered int64, badCurrent bool) {
	t.Helper()
	var input conf.StreamConfig
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Errorf("pinned StreamConfig decode: %v", err)
		return
	}
	built, err := input.Build() // also calls SplitHTTPConfig.Build with effective extra.
	if badCurrent {
		if err == nil || !strings.Contains(err.Error(), "unsupported session placement") {
			t.Errorf("invalid current placement must retain the reader's failure: %v", err)
		}
		return
	}
	if err != nil {
		t.Errorf("pinned XHTTP Build: %v", err)
		return
	}
	if built.ProtocolName != protocol {
		t.Errorf("effective protocol = %q; want %q", built.ProtocolName, protocol)
	}
	for _, transport := range built.TransportSettings {
		if transport.ProtocolName == "xhttp" {
			message, err := transport.Settings.GetInstance()
			if err != nil {
				t.Fatal(err)
			}
			xhttp := message.(*splithttp.Config)
			if xhttp.SessionIDPlacement != placement || xhttp.SessionIDKey != key || xhttp.ScMaxBufferedPosts != buffered {
				t.Errorf("pinned reader = (%q, %q, %d); want (%q, %q, %d)", xhttp.SessionIDPlacement, xhttp.SessionIDKey, xhttp.ScMaxBufferedPosts, placement, key, buffered)
			}
			return
		}
	}
	t.Error("missing typed XHTTP transport")
}

func TestXHTTPCompatGetXrayConfigMixedDuplicates(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "mixed-duplicates.db")); err != nil {
		t.Fatal("could not initialize synthetic database")
	}
	t.Cleanup(func() {
		if database.CloseDB() != nil {
			t.Error("could not close synthetic database")
		}
	})
	if (&SettingService{}).setString("xrayTemplateConfig", `{"outbounds":[{"protocol":"freedom"}]}`) != nil {
		t.Fatal("could not seed synthetic template")
	}
	db := database.GetDB()
	record := model.Inbound{
		Tag: "fixture-xhttp", Enable: true, Listen: "127.0.0.1", Port: 2443,
		Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`,
	}
	if db.Create(&record).Error != nil {
		t.Fatal("could not seed synthetic inbound")
	}
	const ambiguous = `"sessionKey":"a","sessionKey":"b","sessionPlacement":"header",`
	const invalid = `"scMaxBufferedPosts":"bad"`
	const valid = `"scMaxBufferedPosts":1`
	const large = `"scMaxBufferedPosts":9007199254740993`
	for _, method := range []struct{ name, raw string }{
		{"default", ""}, {"splithttp", `,"method":"splithttp"`}, {"mixed-case", `,"method":"XhTtP"`},
	} {
		for _, inExtra := range []bool{false, true} {
			location := "outer"
			if inExtra {
				location = "extra"
			}
			for _, tc := range []struct {
				name, options, placement, key string
				buffered                      int64
				ambiguous, reject             bool
			}{
				{"mixed-valid-last", ambiguous + invalid + `,` + valid, "path", "", 1, true, false},
				{"mixed-invalid-last", ambiguous + valid + `,` + invalid, "", "", 0, true, true},
				{"only-ambiguous-alias", ambiguous + large, "path", "", 9007199254740993, true, false},
				{"only-unrelated-duplicate", `"sessionKey":"b","sessionPlacement":"header",` + invalid + `,` + large, "header", "b", 9007199254740993, false, false},
			} {
				t.Run(method.name+"/"+location+"/"+tc.name, func(t *testing.T) {
					options := `{` + tc.options + `}`
					if inExtra {
						options = `{"path":"/fixture","extra":` + options + `}`
					}
					raw := `{"network":"xhttp"` + method.raw + `,"xhttpSettings":` + options + `}`
					if db.Model(&record).UpdateColumn("stream_settings", raw).Error != nil {
						t.Fatal("could not seed synthetic stream")
					}
					cfg, err := (&XrayService{}).GetXrayConfig()
					if err != nil || cfg == nil || len(cfg.InboundConfigs) != 1 {
						t.Fatal("synthetic stream did not reach the runtime boundary")
					}
					wire := string(cfg.InboundConfigs[0].StreamSettings)
					if tc.ambiguous {
						first, last := strings.Index(wire, `"sessionKey": "a"`), strings.Index(wire, `"sessionKey": "b"`)
						if first < 0 || last <= first || strings.Contains(wire, `"sessionID`) {
							t.Error("ambiguous aliases changed order, were collapsed, or were filled")
						}
					}
					if strings.Count(wire, `"scMaxBufferedPosts"`) != 1 {
						t.Error("unrelated duplicate did not collapse to its last value")
					}
					var stored model.Inbound
					if db.First(&stored, record.Id).Error != nil || stored.StreamSettings != raw {
						t.Error("stored stream changed")
					}

					var parsed conf.StreamConfig
					err = json.Unmarshal([]byte(wire), &parsed)
					if err != nil {
						assertMixedXHTTPDuplicateTypeError(t, err, tc.reject, inExtra)
						return
					}
					built, err := parsed.Build()
					if err != nil || tc.reject {
						assertMixedXHTTPDuplicateTypeError(t, err, tc.reject, !inExtra)
						return
					}
					if built.ProtocolName != "xhttp" {
						t.Fatal("runtime projection changed the selected protocol")
					}
					for _, transport := range built.TransportSettings {
						if transport.ProtocolName != "xhttp" {
							continue
						}
						message, err := transport.Settings.GetInstance()
						if err != nil {
							t.Fatal("could not read the pinned XHTTP transport")
						}
						xhttp := message.(*splithttp.Config)
						if xhttp.SessionIDPlacement != tc.placement || xhttp.SessionIDKey != tc.key || xhttp.ScMaxBufferedPosts != tc.buffered {
							t.Error("typed reader changed alias eligibility or the expected integer")
						}
						return
					}
					t.Error("missing pinned XHTTP transport")
				})
			}
		}
	}
}

func assertMixedXHTTPDuplicateTypeError(t *testing.T, err error, reject, wrongStage bool) {
	t.Helper()
	var problem *json.UnmarshalTypeError
	if !errors.As(err, &problem) || !strings.HasSuffix(problem.Field, "scMaxBufferedPosts") {
		t.Error("expected the reader to reject the invalid integer field")
	} else if !reject || wrongStage {
		t.Error("pinned reader unexpectedly rejected the integer field")
	}
}
