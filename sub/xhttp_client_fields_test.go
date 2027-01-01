package sub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet/splithttp"

	"github.com/coinman-dev/3ax-ui/v2/database"
	"github.com/coinman-dev/3ax-ui/v2/database/model"
)

const xhttpFixtureRouting = `"path":"/fixture","host":"origin.invalid","mode":"packet-up","xPaddingBytes":""`
const xhttpFixturePair = `"sessionPlacement":"header","sessionIDPlacement":"header","sessionKey":"X-Fixture","sessionIDKey":"X-Fixture"`

var xhttpFixtureCases = []struct {
	name, fields, group string
	typed               bool
}{
	{"absent", "", "", false},
	{"empty", `,"sessionPlacement":"","sessionIDKey":""`, `"sessionPlacement":"","sessionIDKey":""`, false},
	{"old_only", `,"sessionPlacement":"header","sessionKey":"X-Fixture"`, xhttpFixturePair, true},
	{"current_only", `,"sessionIDPlacement":"header","sessionIDKey":"X-Fixture"`, xhttpFixturePair, true},
	{"empty_old", `,"sessionPlacement":"","sessionKey":"","sessionIDPlacement":"header","sessionIDKey":"X-Fixture"`, xhttpFixturePair, true},
	{"empty_current", `,"sessionIDPlacement":"","sessionIDKey":"","sessionPlacement":"header","sessionKey":"X-Fixture"`, xhttpFixturePair, true},
	{"both_equal", `,` + xhttpFixturePair, xhttpFixturePair, true},
	{"mixed", `,"sessionPlacement":"header","sessionIDKey":"X-Fixture"`, xhttpFixturePair, true},
	{"explicit_path_without_key", `,"sessionPlacement":"path"`, `"sessionPlacement":"path","sessionIDPlacement":"path"`, false},
	{"literal_string", `,"sessionIDKey":" X-Fixture "`, `"sessionIDKey":" X-Fixture ","sessionKey":" X-Fixture "`, false},
	{"placement_conflict", `,"sessionPlacement":"path","sessionIDPlacement":"header","sessionKey":"X-Fixture"`, `"sessionPlacement":"path","sessionIDPlacement":"header","sessionKey":"X-Fixture"`, false},
	{"key_conflict", `,"sessionIDPlacement":"header","sessionKey":"left","sessionIDKey":"right"`, `"sessionIDPlacement":"header","sessionKey":"left","sessionIDKey":"right"`, false},
	{"unsupported_member", `,"sessionPlacement":"header","sessionKey":null`, `"sessionPlacement":"header","sessionKey":null`, false},
	{"unsupported_number", `,"sessionIDPlacement":9007199254740993,"sessionKey":"X-Fixture"`, `"sessionIDPlacement":9007199254740993,"sessionKey":"X-Fixture"`, false},
	{"empty_extra", `,"sessionPlacement":"header","extra":{}`, "", false},
	{"null_extra", `,"sessionPlacement":"header","extra":null`, "", false},
	{"bad_extra", `,"sessionPlacement":"header","extra":9007199254740993`, "", false},
	{"inner_only", `,"sessionPlacement":"path","sessionIDPlacement":"cookie","extra":{"sessionPlacement":"header","sessionKey":"X-Fixture","noSSEHeader":true}`, xhttpFixturePair, true},
	{"inactive_duplicates", `,"sessionPlacement":"path","\u0073essionPlacement":"cookie","extra":{"sessionIDPlacement":"header","sessionIDKey":"X-Fixture"}`, xhttpFixturePair, true},
	{"duplicate_option", `,"sessionPlacement":"path","\u0073essionPlacement":"header","sessionKey":"X-Fixture"`, `"sessionPlacement":"header","sessionKey":"X-Fixture"`, false},
	{"duplicate_extra", `,"extra":{"sessionPlacement":"path"},"\u0065xtra":{"sessionPlacement":"header","sessionKey":"X-Fixture"}`, `"sessionPlacement":"header","sessionKey":"X-Fixture"`, false},
}

var fixtureSessionNames = []string{"sessionPlacement", "sessionIDPlacement", "sessionKey", "sessionIDKey"}

func expectFixtureLinkAliases(t *testing.T, fields map[string]any, group string) {
	t.Helper()
	var input map[string]any
	if json.Unmarshal([]byte("{"+group+"}"), &input) != nil {
		t.Fatal("invalid alias test expectation")
	}
	out := make(map[string]any)
	for key, value := range input {
		if s, ok := value.(string); ok && s != "" {
			out[key] = s
		}
	}
	assertFeedExportFields(t, fields, out)
}

func expectFixtureTypedXHTTP(t *testing.T, raw []byte) {
	t.Helper()
	var settings conf.SplitHTTPConfig
	if json.Unmarshal(raw, &settings) != nil {
		t.Error("pinned XHTTP reader could not decode projected settings")
		return
	}
	built, err := settings.Build()
	if err != nil {
		t.Error("pinned XHTTP reader could not build projected settings")
		return
	}
	if cfg, ok := built.(*splithttp.Config); !ok || cfg.GetSessionIDPlacement() != "header" || cfg.GetSessionIDKey() != "X-Fixture" {
		t.Error("pinned typed XHTTP reader did not receive configured session fields")
	}
}

func TestXHTTPClientFieldsLinks(t *testing.T) {
	for _, tc := range xhttpFixtureCases {
		for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
			t.Run(tc.name+"/"+string(protocol), func(t *testing.T) {
				link := feedExportXhttpLink(protocol, "{"+xhttpFixtureRouting+tc.fields+"}")
				flat, extra := feedExportLinkFields(t, protocol, link)
				if flat["path"] != "/fixture" || flat["host"] != "origin.invalid" || flat["mode"] != "packet-up" {
					t.Error("XHTTP path, host or mode changed")
				}
				expectFixtureLinkAliases(t, extra, tc.group)
				if len(extra) == 0 {
					if _, present := flat["extra"]; present {
						t.Error("empty extra emitted")
					}
				}
				if tc.typed {
					raw, err := json.Marshal(map[string]any{"path": flat["path"], "host": flat["host"], "mode": flat["mode"], "extra": extra})
					if err != nil {
						t.Fatal("cannot encode reader fixture")
					}
					expectFixtureTypedXHTTP(t, raw)
				}
			})
		}
	}
}

func TestXHTTPClientFieldsLinkNumbers(t *testing.T) {
	const settings = `{` + xhttpFixtureRouting + `,"sessionPlacement":"header","uplinkChunkSize":512,"xmux":{"hKeepAlivePeriod":9007199254740993}}`
	for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
		t.Run(string(protocol), func(t *testing.T) {
			link := feedExportXhttpLink(protocol, settings)
			fields, _ := feedExportLinkFields(t, protocol, link)
			var extraRaw json.RawMessage
			if protocol == model.VMESS {
				raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(link, "vmess://"))
				if err != nil {
					t.Fatal("bad VMess fixture")
				}
				var obj struct{ Extra json.RawMessage }
				if json.Unmarshal(raw, &obj) != nil {
					t.Fatal("bad VMess object")
				}
				extraRaw = obj.Extra
			} else {
				extraRaw = json.RawMessage(fields["extra"].(string))
			}
			var obj struct {
				Xmux               map[string]json.RawMessage
				SessionIDPlacement string
				UplinkChunkSize    json.RawMessage
			}
			if json.Unmarshal(extraRaw, &obj) != nil || obj.SessionIDPlacement != "header" {
				t.Error("numeric fixture did not activate aliasing")
			}
			if string(obj.Xmux["hKeepAlivePeriod"]) != "9007199254740993" || string(obj.UplinkChunkSize) != "512" {
				t.Error("numeric payload changed on the aliasing path")
			}
		})
	}
}

// Read the actual link, keeping extra as raw JSON for the typed reader.
func xhttpRawNumericLink(t *testing.T, protocol model.Protocol, input string) conf.SplitHTTPConfig {
	t.Helper()
	link := feedExportXhttpLink(protocol, input)
	var reader conf.SplitHTTPConfig
	if protocol == model.VMESS {
		payload, ok := strings.CutPrefix(link, "vmess://")
		if !ok {
			t.Fatal("expected VMess link")
		}
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil || json.Unmarshal(raw, &reader) != nil {
			t.Fatal("cannot decode VMess link with the pinned reader")
		}
	} else {
		parsed, err := url.Parse(link)
		if err != nil || parsed.Scheme != string(protocol) {
			t.Fatal("invalid fixture link")
		}
		query, err := url.ParseQuery(parsed.RawQuery)
		if err != nil || len(query["extra"]) != 1 {
			t.Fatal("expected one raw extra parameter")
		}
		reader.Host, reader.Path, reader.Mode = query.Get("host"), query.Get("path"), query.Get("mode")
		reader.Extra = json.RawMessage(query.Get("extra"))
	}
	if len(reader.Extra) == 0 {
		t.Fatal("missing actual link extra")
	}
	return reader
}

func TestXHTTPClientFieldsRawLinkIntegers(t *testing.T) {
	for _, number := range []struct {
		token string
		want  int64
	}{
		{"10e-1", 1}, {"1.0", 1}, {"1e0", 1}, {"1", 1}, {"9007199254740993", 9007199254740993},
	} {
		for _, spelling := range []string{"sessionPlacement", "sessionIDPlacement"} {
			fields := `"` + spelling + `":"header","xmux":{"hKeepAlivePeriod":` + number.token + `},` +
				`"uplinkChunkSize":0.0,"scMaxEachPostBytes":1e6,"scMinPostsIntervalMs":-0.00`
			for _, shape := range []struct{ name, fields string }{
				{"outer", fields},
				{"nested", `"sessionPlacement":"query","xmux":{"hKeepAlivePeriod":9},"extra":{` + fields + `}`},
			} {
				for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
					t.Run(number.token+"/"+spelling+"/"+shape.name+"/"+string(protocol), func(t *testing.T) {
						reader := xhttpRawNumericLink(t, protocol, `{`+xhttpFixtureRouting+`,`+shape.fields+`}`)
						extra := xhttpFixtureObject(t, reader.Extra)
						for _, field := range []string{"sessionPlacement", "sessionIDPlacement"} {
							if string(extra[field]) != `"header"` {
								t.Errorf("missing or incorrect alias %s", field)
							}
						}
						for _, field := range []string{"uplinkChunkSize", "scMaxEachPostBytes", "scMinPostsIntervalMs"} {
							if _, present := extra[field]; present {
								t.Errorf("stock numeric field %s leaked into link", field)
							}
						}
						xmux := xhttpFixtureObject(t, extra["xmux"])
						want, err := json.Marshal(number.want)
						if err != nil || !bytes.Equal(xmux["hKeepAlivePeriod"], want) {
							t.Error("raw keep-alive value must be an exact integer token")
						}
						built, err := reader.Build()
						if err != nil {
							t.Fatal("pinned reader rejected actual link extra")
						}
						cfg := built.(*splithttp.Config)
						if cfg.GetSessionIDPlacement() != "header" || cfg.GetXmux().GetHKeepAlivePeriod() != number.want {
							t.Error("pinned reader got incorrect placement or keep-alive")
						}
					})
				}
			}
		}
	}
}

func TestXHTTPClientFieldsOtherRawLinkIntegers(t *testing.T) {
	const fields = `"uplinkChunkSize":512.0,"scMinPostsIntervalMs":10e-1,"scMaxEachPostBytes":2e3,` +
		`"xmux":{"maxConnections":4.0,"cMaxReuseTimes":2e0,"hMaxRequestTimes":30e-1,"hMaxReusableSecs":4E0,"unknown":6e0}`
	for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
		t.Run(string(protocol), func(t *testing.T) {
			reader := xhttpRawNumericLink(t, protocol, `{`+xhttpFixtureRouting+`,"sessionPlacement":"header",`+fields+`}`)
			extra := xhttpFixtureObject(t, reader.Extra)
			xmux := xhttpFixtureObject(t, extra["xmux"])
			for key, want := range map[string]string{"uplinkChunkSize": "512", "scMinPostsIntervalMs": "1", "scMaxEachPostBytes": "2000"} {
				if string(extra[key]) != want {
					t.Errorf("incorrect integer token for %s", key)
				}
			}
			for key, want := range map[string]string{"maxConnections": "4", "cMaxReuseTimes": "2", "hMaxRequestTimes": "3", "hMaxReusableSecs": "4", "unknown": "6e0"} {
				if string(xmux[key]) != want {
					t.Errorf("incorrect token for xmux.%s", key)
				}
			}
			if _, err := reader.Build(); err != nil {
				t.Error("pinned reader rejected actual link ranges")
			}
		})
	}
}

func TestXHTTPClientFieldsRawLinkIntegerControls(t *testing.T) {
	for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
		t.Run(string(protocol)+"/ordinary", func(t *testing.T) {
			reader := xhttpRawNumericLink(t, protocol, `{`+xhttpFixtureRouting+`,"xmux":{"hKeepAlivePeriod":10e-1}}`)
			extra := xhttpFixtureObject(t, reader.Extra)
			if len(extra) != 1 || string(extra["xmux"]) == "" {
				t.Fatal("ordinary link only needs xmux")
			}
			if xmux := xhttpFixtureObject(t, extra["xmux"]); string(xmux["hKeepAlivePeriod"]) != "1" {
				t.Error("ordinary link serialization changed")
			}
			if _, err := reader.Build(); err != nil {
				t.Error("pinned reader rejected ordinary link")
			}
		})
		t.Run(string(protocol)+"/fraction", func(t *testing.T) {
			reader := xhttpRawNumericLink(t, protocol, `{`+xhttpFixtureRouting+`,"sessionPlacement":"header","xmux":{"hKeepAlivePeriod":15e-1}}`)
			extra := xhttpFixtureObject(t, reader.Extra)
			if xmux := xhttpFixtureObject(t, extra["xmux"]); string(xmux["hKeepAlivePeriod"]) != "15e-1" {
				t.Error("nonintegral value rewritten")
			}
			if _, err := reader.Build(); err == nil {
				t.Error("original nonintegral value must remain unsupported")
			}
		})
	}
}

func xhttpFixtureController(t *testing.T, stream string) *gin.Engine {
	t.Helper()
	seedFeedExportInbound(t, model.VLESS, `{"clients":[`+feedExportClient+`]}`, stream)
	svc := NewSubService(false, "-io", "")
	ctrl := &SUBController{
		subPath: "/sub/", subJsonPath: "/json/", jsonEnabled: true, updateInterval: "12",
		subService: svc, subJsonService: NewSubJsonService("", "", "", "", svc),
	}
	router := gin.New()
	ctrl.initRouter(&router.RouterGroup)
	return router
}

const xhttpFixtureStream = `{"network":"xhttp","security":"none","xhttpSettings":`

func xhttpFixtureConfigs(t *testing.T, router *gin.Engine, route string, asList bool) []json.RawMessage {
	t.Helper()
	rec := getTun(t, router, route, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON handler status %d", rec.Code)
	}
	if rec.Header().Get("Subscription-Userinfo") != "upload=0; download=0; total=0; expire=0" || rec.Header().Get("Profile-Update-Interval") != "12" {
		t.Error("existing subscription headers changed")
	}
	if !asList {
		return []json.RawMessage{rec.Body.Bytes()}
	}
	var configs []json.RawMessage
	if json.Unmarshal(rec.Body.Bytes(), &configs) != nil {
		t.Fatal("expected JSON config list")
	}
	return configs
}

func xhttpFixtureOutbound(t *testing.T, raw json.RawMessage) (json.RawMessage, string) {
	t.Helper()
	var cfg struct {
		Outbounds []struct {
			Protocol       string
			StreamSettings map[string]json.RawMessage
			Settings       struct{ Vnext []struct{ Address string } }
		}
	}
	if json.Unmarshal(raw, &cfg) != nil || len(cfg.Outbounds) == 0 || cfg.Outbounds[0].Protocol != "vless" || len(cfg.Outbounds[0].Settings.Vnext) != 1 {
		t.Fatal("expected legacy VLESS outbound")
	}
	return cfg.Outbounds[0].StreamSettings["xhttpSettings"], cfg.Outbounds[0].Settings.Vnext[0].Address
}

func xhttpFixtureObject(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		t.Fatal("expected an XHTTP object")
	}
	return fields
}

func expectFixtureJSONAliases(t *testing.T, input, output []byte, group string) {
	t.Helper()
	original, got := xhttpFixtureObject(t, input), xhttpFixtureObject(t, output)
	outerExtra, originalNested := original["extra"]
	gotExtra, nested := got["extra"]
	if nested != originalNested {
		t.Fatal("XHTTP extra changed shape")
	}
	if originalNested {
		delete(original, "extra")
		delete(got, "extra")
		assertFixtureRawFields(t, got, original)
		if outerExtra[0] != '{' {
			if !bytes.Equal(outerExtra, gotExtra) {
				t.Error("null or unsupported extra changed")
			}
			return
		}
		original, got = xhttpFixtureObject(t, outerExtra), xhttpFixtureObject(t, gotExtra)
	}
	wantGroup := xhttpFixtureObject(t, []byte("{"+group+"}"))
	for _, name := range fixtureSessionNames {
		delete(original, name)
		if value, exists := wantGroup[name]; exists {
			original[name] = value
		}
	}
	assertFixtureRawFields(t, got, original)
}

func assertFixtureRawFields(t *testing.T, got, want map[string]json.RawMessage) {
	t.Helper()
	for key, raw := range want {
		var have, expect bytes.Buffer
		if json.Compact(&have, got[key]) != nil || json.Compact(&expect, raw) != nil || !bytes.Equal(have.Bytes(), expect.Bytes()) {
			t.Errorf("missing or changed JSON field %s", key)
		}
	}
	for key := range got {
		if _, exists := want[key]; !exists {
			t.Errorf("unexpected JSON field %s", key)
		}
	}
}

func TestXHTTPClientFieldsJSON(t *testing.T) {
	router := xhttpFixtureController(t, xhttpFixtureStream+`{`+xhttpFixtureRouting+`}}`)
	db := database.GetDB()
	setStream := func(t *testing.T, stream string) {
		t.Helper()
		if err := db.Model(&model.Inbound{}).Where("tag = ?", "fixture").Update("stream_settings", stream).Error; err != nil {
			t.Fatal("cannot update synthetic inbound")
		}
	}
	checkSaved := func(t *testing.T, stream string) {
		t.Helper()
		var saved model.Inbound
		if db.Where("tag = ?", "fixture").First(&saved).Error != nil || saved.StreamSettings != stream {
			t.Fatal("saved stream settings changed")
		}
	}
	for _, tc := range xhttpFixtureCases {
		t.Run(tc.name, func(t *testing.T) {
			input := "{" + xhttpFixtureRouting + tc.fields + "}"
			stream := xhttpFixtureStream + input + "}"
			setStream(t, stream)
			single := xhttpFixtureConfigs(t, router, "/json/fixture-sub", false)
			list := xhttpFixtureConfigs(t, router, "/sub/fixture-sub?format=json", true)
			if len(list) != 1 {
				t.Fatal("one link must produce one config in the list")
			}
			for _, raw := range []json.RawMessage{single[0], list[0]} {
				output, _ := xhttpFixtureOutbound(t, raw)
				expectFixtureJSONAliases(t, []byte(input), output, tc.group)
				for _, token := range []string{`"\u0073essionPlacement"`, `"\u0065xtra"`} {
					if strings.Contains(input, token) && !bytes.Contains(output, []byte(token)) {
						t.Error("an ambiguous or inactive raw member was discarded")
					}
				}
				if tc.typed {
					expectFixtureTypedXHTTP(t, output)
				}
			}
			checkSaved(t, stream)
		})
	}
	t.Run("ordered_multi_exact_numbers", func(t *testing.T) {
		const input = `{` + xhttpFixtureRouting + `,
			"extra" : {
				"sessionPlacement" : "",
				"sessionIDPlacement" : "header", "sessionKey" : "X-Fixture",
				"scMaxBufferedPosts" : 31, "fixtureValue" : 9007199254740993
			}
		}`
		const stream = xhttpFixtureStream + input + `,"externalProxy":[{"dest":"z.invalid","port":8443,"forceTls":"same","remark":"first"},{"dest":"a.invalid","port":9443,"forceTls":"same","remark":"second"}]}`
		setStream(t, stream)
		for _, route := range []string{"/json/fixture-sub", "/sub/fixture-sub?format=json"} {
			configs := xhttpFixtureConfigs(t, router, route, true)
			if len(configs) != 2 {
				t.Fatal("expected two configs")
			}
			for i, address := range []string{"z.invalid", "a.invalid"} {
				output, gotAddress := xhttpFixtureOutbound(t, configs[i])
				if gotAddress != address {
					t.Error("JSON config list did not retain endpoint order")
				}
				expectFixtureJSONAliases(t, []byte(input), output, xhttpFixturePair)
			}
		}
		checkSaved(t, stream)
	})
}

func TestXHTTPClientFieldsFollowupPlacement(t *testing.T) {
	router := xhttpFixtureController(t, xhttpFixtureStream+`{`+xhttpFixtureRouting+`}}`)
	for _, placement := range []string{"sessionPlacement", "sessionIDPlacement"} {
		for _, key := range []string{"", `,"sessionKey":"X-Fixture"`, `,"sessionIDKey":"X-Fixture"`} {
			group := `"` + placement + `":"HEADER"` + key
			for _, nested := range []bool{false, true} {
				name := placement
				if key != "" {
					name += "/" + strings.Split(key, `"`)[1]
				}
				fields := group
				if nested {
					name += "/extra"
					fields = `"sessionPlacement":"query","extra":{` + group + `}`
				}
				t.Run(name, func(t *testing.T) {
					input := `{` + xhttpFixtureRouting + `,` + fields + `}`
					for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
						t.Run(string(protocol), func(t *testing.T) {
							_, extra := feedExportLinkFields(t, protocol, feedExportXhttpLink(protocol, input))
							expectFixtureLinkAliases(t, extra, group)
						})
					}
					stream := xhttpFixtureStream + input + `}`
					if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", "fixture").Update("stream_settings", stream).Error; err != nil {
						t.Fatal("could not set synthetic stream")
					}
					for i, route := range []string{"/json/fixture-sub", "/sub/fixture-sub?format=json"} {
						configs := xhttpFixtureConfigs(t, router, route, i == 1)
						if len(configs) != 1 {
							t.Fatal("expected one JSON config")
						}
						output, _ := xhttpFixtureOutbound(t, configs[0])
						expectFixtureJSONAliases(t, []byte(input), output, group)
						// Check the pinned reader against the original profile, not the other spelling.
						accepts := func(raw []byte) bool {
							var cfg conf.SplitHTTPConfig
							if json.Unmarshal(raw, &cfg) != nil {
								return false
							}
							_, err := cfg.Build()
							return err == nil
						}
						if accepts(output) != accepts([]byte(input)) {
							t.Error("new placement spelling changed pinned reader acceptance")
						}
					}
				})
			}
		}
	}
}

func TestXHTTPClientFieldsFollowupLinkDefaults(t *testing.T) {
	for _, tc := range []struct{ name, options, retain string }{
		{"defaults", `"uplinkChunkSize":0.0,"scMaxEachPostBytes":1e6,"scMinPostsIntervalMs":-0.00`, ""},
		{"not_defaults", `"uplinkChunkSize":1e-40,"scMaxEachPostBytes":1000000.00000000001,"scMinPostsIntervalMs":9007199254740993`, `"scMinPostsIntervalMs":9007199254740993`},
	} {
		for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
			t.Run(tc.name+"/"+string(protocol), func(t *testing.T) {
				link := feedExportXhttpLink(protocol, `{`+xhttpFixtureRouting+`,"sessionPlacement":"header",`+tc.options+`}`)
				fields, extra := feedExportLinkFields(t, protocol, link)
				if extra["sessionIDPlacement"] != "header" {
					t.Error("did not exercise aliasing")
				}
				for _, field := range []string{"uplinkChunkSize", "scMaxEachPostBytes", "scMinPostsIntervalMs"} {
					if _, present := extra[field]; present != (tc.retain != "") {
						t.Errorf("wrong link filtering for %s", field)
					}
				}
				if tc.retain != "" {
					var encoded string
					if protocol == model.VMESS {
						raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(link, "vmess://"))
						if err != nil {
							t.Fatal("bad VMess fixture")
						}
						encoded = string(raw)
					} else {
						encoded = fields["extra"].(string)
					}
					var compact bytes.Buffer
					if json.Compact(&compact, []byte(encoded)) != nil || !strings.Contains(compact.String(), tc.retain) {
						t.Error("unrelated integer token changed")
					}
				}
			})
		}
	}
}

func TestXHTTPClientFieldsFollowupJSONIntegers(t *testing.T) {
	router := xhttpFixtureController(t, xhttpFixtureStream+`{`+xhttpFixtureRouting+`}}`)
	for _, tc := range []struct {
		name, token string
		want        int64
	}{
		{"decimal", "1.0", 1}, {"exponent", "1e0", 1},
		{"large_integer", "9007199254740993", 9007199254740993},
		{"large_exact_decimal", "9007199254740993.00", 9007199254740993},
		{"decimal_shift", "10.00e-1", 1},
	} {
		for _, nested := range []bool{false, true} {
			name := tc.name
			if nested {
				name += "/extra"
			}
			t.Run(name, func(t *testing.T) {
				fields := `"sessionPlacement":"header","scMaxBufferedPosts":` + tc.token + `,"uplinkChunkSize":512.0,"xmux":{"hKeepAlivePeriod":10e-1},"unknown":1e0`
				if nested {
					fields = `"sessionPlacement":"query","serverMaxHeaderBytes":6400.0,"extra":{` + fields + `},"scMaxBufferedPosts":2e0`
				}
				stream := xhttpFixtureStream + `{` + xhttpFixtureRouting + `,` + fields + `}}`
				if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", "fixture").Update("stream_settings", stream).Error; err != nil {
					t.Fatal("could not set synthetic stream")
				}
				for i, route := range []string{"/json/fixture-sub", "/sub/fixture-sub?format=json"} {
					configs := xhttpFixtureConfigs(t, router, route, i == 1)
					if len(configs) != 1 {
						t.Fatal("expected one JSON config")
					}
					output, _ := xhttpFixtureOutbound(t, configs[0])
					obj := xhttpFixtureObject(t, output)
					if nested {
						if string(obj["sessionPlacement"]) != `"query"` || obj["sessionIDPlacement"] != nil {
							t.Error("inactive outer session fields changed")
						}
						obj = xhttpFixtureObject(t, obj["extra"])
					}
					if string(obj["unknown"]) != "1e0" {
						t.Error("unknown number rewritten")
					}
					var typed conf.SplitHTTPConfig
					if json.Unmarshal(output, &typed) != nil {
						t.Error("pinned XHTTP reader failed to decode integral settings")
						continue
					}
					built, err := typed.Build()
					if err != nil {
						t.Error("pinned XHTTP reader failed to build integral settings")
						continue
					}
					cfg := built.(*splithttp.Config)
					if cfg.GetSessionIDPlacement() != "header" || cfg.GetScMaxBufferedPosts() != tc.want || cfg.GetUplinkChunkSize().GetTo() != 512 || cfg.GetXmux().GetHKeepAlivePeriod() != 1 {
						t.Error("pinned reader did not receive exact integral settings")
					}
				}
			})
		}
	}
}

func TestXHTTPClientFieldsOnlyXHTTP(t *testing.T) {
	const group = `"sessionPlacement":"header","sessionKey":"X-Fixture"`
	const input = `{` + xhttpFixtureRouting + `,` + group + `}`
	const stream = `{"network":"ws","security":"none","wsSettings":{"path":"/fixture"},"xhttpSettings":` + input + `}`
	inbound := &model.Inbound{
		Protocol: model.VLESS, Port: 443, Listen: "origin.invalid", Remark: "fixture",
		Settings: `{"clients":[` + feedExportClient + `]}`, StreamSettings: stream,
	}
	fields, _ := feedExportLinkFields(t, model.VLESS, NewSubService(false, "-i", "").getLink(inbound, "fixture"))
	if fields["type"] != "ws" || fields["extra"] != nil {
		t.Error("inactive XHTTP settings changed a WS link")
	}
	router := xhttpFixtureController(t, stream)
	for _, route := range []struct {
		path string
		list bool
	}{
		{"/json/fixture-sub", false}, {"/sub/fixture-sub?format=json", true},
	} {
		configs := xhttpFixtureConfigs(t, router, route.path, route.list)
		if len(configs) != 1 {
			t.Fatal("expected one WS config")
		}
		output, _ := xhttpFixtureOutbound(t, configs[0])
		expectFixtureJSONAliases(t, []byte(input), output, group)
	}
}

func TestXHTTPClientFieldsStockHTTP(t *testing.T) {
	router := xhttpFixtureController(t, xhttpFixtureStream+`{`+xhttpFixtureRouting+`}}`)
	// Body digests of the synthetic stock fixture from the unmodified V2 seed.
	for _, tc := range []struct{ route, digest string }{
		{"/json/fixture-sub", "f02b23038b31b785ac549394bd44737463bb526e1ddda1ac970cce0dee9335f6"},
		{"/sub/fixture-sub?format=json", "75a1178a5b1881eb43913c5dc1db60ae898899434e8d83e99fe295e68f2ed757"},
	} {
		rec := getTun(t, router, tc.route, nil)
		if rec.Code != http.StatusOK {
			t.Fatal("stock JSON request failed")
		}
		if digest := sha256.Sum256(rec.Body.Bytes()); hex.EncodeToString(digest[:]) != tc.digest {
			t.Error("stock JSON bytes differ from V2 seed")
		}
		if !reflect.DeepEqual(rec.Header().Values("Subscription-Userinfo"), []string{"upload=0; download=0; total=0; expire=0"}) {
			t.Error("stock JSON userinfo header changed")
		}
	}
}
