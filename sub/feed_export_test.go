package sub

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/coinman-dev/3ax-ui/v2/database"
	"github.com/coinman-dev/3ax-ui/v2/database/model"
	"github.com/coinman-dev/3ax-ui/v2/web/service"
)

const feedExportClient = `{"id":"fixture-id","password":"fixture-password","email":"fixture","subId":"fixture-sub","enable":true,"security":"auto"}`

func feedExportXhttpLink(protocol model.Protocol, settings string) string {
	inbound := &model.Inbound{
		Listen: "feed.invalid", Port: 443, Protocol: protocol, Remark: "fixture",
		Settings:       `{"clients":[` + feedExportClient + `],"encryption":"none"}`,
		StreamSettings: `{"network":"xhttp","security":"none","xhttpSettings":` + settings + `}`,
	}
	return NewSubService(false, "-i", "").getLink(inbound, "fixture")
}

func feedExportLinkFields(t *testing.T, protocol model.Protocol, link string) (map[string]any, map[string]any) {
	t.Helper()
	if protocol == model.VMESS {
		payload, ok := strings.CutPrefix(link, "vmess://")
		if !ok {
			t.Fatal("expected a VMess link")
		}
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			t.Fatal("invalid VMess Base64 payload")
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal("invalid VMess JSON payload")
		}
		extra, _ := obj["extra"].(map[string]any)
		return obj, extra
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme != string(protocol) {
		t.Fatal("unexpected link scheme or invalid URL")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		t.Fatal("invalid link query")
	}
	fields := make(map[string]any, len(query))
	for key, values := range query {
		if len(values) != 1 {
			t.Errorf("unexpected repeated query field %s", key)
		}
		fields[key] = values[0]
	}
	var extra map[string]any
	if raw, found := fields["extra"]; found && json.Unmarshal([]byte(raw.(string)), &extra) != nil {
		t.Fatal("invalid JSON in extra query field")
	}
	return fields, extra
}

func assertFeedExportFields(t *testing.T, got, want map[string]any) {
	t.Helper()
	for field, value := range want {
		if !reflect.DeepEqual(got[field], value) {
			t.Errorf("absent or incorrect exported field %s", field)
		}
	}
	for field := range got {
		if _, ok := want[field]; !ok {
			t.Errorf("unexpected exported field %s", field)
		}
	}
}

func TestXhttpClientFieldsFeedExport(t *testing.T) {
	const clientFields = `"uplinkHTTPMethod":"GET","uplinkDataPlacement":"header","uplinkDataKey":"X-Data",
		"uplinkChunkSize":512,"sessionPlacement":"header","sessionKey":"X-Session",
		"seqPlacement":"query","seqKey":"seq","scMaxEachPostBytes":"124000-156000",
		"scMinPostsIntervalMs":"0-40","xmux":{"maxConcurrency":"4-8","cMaxReuseTimes":0},
		"noGRPCHeader":true,"headers":{"X-Fixture":"value & more"}`
	const settings = `{"path":"/fixture","host":"origin.invalid","mode":"packet-up",` + clientFields + `,
		"noSSEHeader":true,"scMaxBufferedPosts":42,"scStreamUpServerSecs":"10-20",
		"serverMaxHeaderBytes":9000,"unrelated":"not-for-export",
		"xPaddingBytes":"80-600","xPaddingObfsMode":true,"xPaddingKey":"p",
		"xPaddingHeader":"X-Pad","xPaddingPlacement":"header","xPaddingMethod":"repeat-x"}`
	padding := map[string]any{
		"xPaddingObfsMode": true, "xPaddingKey": "p", "xPaddingHeader": "X-Pad",
		"xPaddingPlacement": "header", "xPaddingMethod": "repeat-x",
	}
	for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
		t.Run(string(protocol), func(t *testing.T) {
			fields, extra := feedExportLinkFields(t, protocol, feedExportXhttpLink(protocol, settings))
			if fields["x_padding_bytes"] != "80-600" || fields["path"] != "/fixture" || fields["host"] != "origin.invalid" {
				t.Error("legacy XHTTP flat fields changed")
			}
			var want map[string]any
			if err := json.Unmarshal([]byte("{"+clientFields+"}"), &want); err != nil {
				t.Fatal("invalid expected fixture fields")
			}
			want["sessionIDPlacement"] = "header"
			want["sessionIDKey"] = "X-Session"
			if protocol == model.VMESS {
				for k, v := range padding {
					if fields[k] != v {
						t.Errorf("legacy VMess padding field %s changed", k)
					}
				}
			} else {
				want["xPaddingBytes"] = "80-600"
				for k, v := range padding {
					want[k] = v
				}
			}
			assertFeedExportFields(t, extra, want)
			for _, field := range []string{"noSSEHeader", "scMaxBufferedPosts", "scStreamUpServerSecs", "serverMaxHeaderBytes", "unrelated"} {
				if _, exists := fields[field]; exists {
					t.Errorf("unexpected flat field %s", field)
				}
			}
		})
	}
}

func TestXhttpDefaultLinksFeedExport(t *testing.T) {
	const empty = `{"path":"/","host":"","mode":"auto"}`
	const legacy = `{"path":"/","host":"","mode":"auto","xPaddingBytes":"100-1000"}`
	const defaults = `{"path":"/","host":"","mode":"auto","xPaddingBytes":"100-1000",
		"xPaddingObfsMode":false,"xPaddingKey":"inactive","noGRPCHeader":false,
		"uplinkHTTPMethod":"","uplinkDataPlacement":"","uplinkDataKey":"",
		"sessionPlacement":"","sessionKey":"","seqPlacement":"","seqKey":"",
		"uplinkChunkSize":0,"scMaxEachPostBytes":"1000000","scMinPostsIntervalMs":0,
		"headers":{},"xmux":{},"noSSEHeader":true,"scMaxBufferedPosts":30,"serverMaxHeaderBytes":8192}`
	for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
		t.Run(string(protocol), func(t *testing.T) {
			got := feedExportXhttpLink(protocol, defaults)
			if got != feedExportXhttpLink(protocol, legacy) {
				t.Error("stock fields must not change the legacy default link")
			}
			fields, extra := feedExportLinkFields(t, protocol, got)
			if fields["x_padding_bytes"] != "100-1000" {
				t.Error("legacy default padding changed")
			}
			if protocol != model.VMESS {
				assertFeedExportFields(t, extra, map[string]any{"xPaddingBytes": "100-1000"})
			} else if _, exists := fields["extra"]; exists {
				t.Error("unexpected VMess extra for default settings")
			}
			fields, _ = feedExportLinkFields(t, protocol, feedExportXhttpLink(protocol, empty))
			if _, exists := fields["extra"]; exists {
				t.Error("unexpected extra for a legacy inbound with unset fields")
			}
		})
	}
}

func TestXhttpNestedExtraFeedExport(t *testing.T) {
	const routing = `"path":"/fixture","mode":"packet-up"`
	for _, tc := range []struct {
		name, options, host, paddingBytes, paddingKey string
		extra                                         map[string]any
	}{
		{
			name: "nested", host: "fixture.invalid",
			options: `"host":"fixture.invalid","xPaddingBytes":"","uplinkHTTPMethod":"POST",
				"extra":{"uplinkHTTPMethod":"GET","uplinkDataPlacement":"header","uplinkDataKey":"X-Test","noSSEHeader":true}`,
			extra: map[string]any{"uplinkHTTPMethod": "GET", "uplinkDataPlacement": "header", "uplinkDataKey": "X-Test"},
		},
		{
			name: "overrides", host: "fixture.invalid", paddingBytes: "90-600", paddingKey: "inner",
			options: `"host":"fixture.invalid","xPaddingBytes":"80-500","xPaddingObfsMode":true,
				"xPaddingKey":"outer","xPaddingHeader":"X-Outer","headers":{"X-Top":"outer"},
				"noGRPCHeader":true,"uplinkChunkSize":512,"extra":{"headers":{"X-Inner":"ok"},
				"xPaddingBytes":"90-600","xPaddingObfsMode":true,"xPaddingKey":"inner",
				"scMaxBufferedPosts":16,"extra":{"seqKey":"not-recursive"},"unrelated":"skip",
				"path":"/ignored","host":"ignored.invalid","mode":"auto"}`,
			extra: map[string]any{"headers": map[string]any{"X-Inner": "ok"}},
		},
		{
			name: "nested_only", host: "fixture.invalid",
			options: `"host":"fixture.invalid","extra":{"sessionPlacement":"header","sessionKey":"X-Session"}`,
			extra:   map[string]any{"sessionPlacement": "header", "sessionIDPlacement": "header", "sessionKey": "X-Session", "sessionIDKey": "X-Session"},
		},
		{
			name: "empty_extra", host: "fixture.invalid",
			options: `"host":"fixture.invalid","xPaddingBytes":"","uplinkHTTPMethod":"POST","extra":{}`,
		},
		{
			name: "null_extra", host: "fixture.invalid",
			options: `"host":"fixture.invalid","xPaddingBytes":"80-500","uplinkHTTPMethod":"POST","extra":null`,
		},
		{
			name:    "no_inactive_host_header",
			options: `"headers":{"Host":"inactive.invalid"},"extra":{}`,
		},
	} {
		for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
			t.Run(tc.name+"/"+string(protocol), func(t *testing.T) {
				fields, extra := feedExportLinkFields(t, protocol, feedExportXhttpLink(protocol, "{"+routing+","+tc.options+"}"))
				if fields["path"] != "/fixture" || fields["host"] != tc.host || fields["mode"] != "packet-up" {
					t.Error("outer path, host or mode was not preserved")
				}
				if protocol == model.VMESS && fields["type"] != "none" {
					t.Error("legacy Go VMess type changed")
				}
				want := make(map[string]any)
				for key, value := range tc.extra {
					want[key] = value
				}
				if tc.paddingBytes != "" {
					if fields["x_padding_bytes"] != tc.paddingBytes {
						t.Error("flat padding did not come from nested extra")
					}
					if protocol == model.VMESS {
						if fields["xPaddingObfsMode"] != true || fields["xPaddingKey"] != tc.paddingKey {
							t.Error("missing nested padding at legacy VMess keys")
						}
					} else {
						want["xPaddingBytes"], want["xPaddingKey"], want["xPaddingObfsMode"] = tc.paddingBytes, tc.paddingKey, true
					}
				} else if _, present := fields["x_padding_bytes"]; present {
					t.Error("exported padding absent from nested extra")
				}
				for _, key := range []string{"xPaddingHeader", "scMaxBufferedPosts", "noSSEHeader", "unrelated"} {
					if _, present := fields[key]; present {
						t.Errorf("unexpected top-level field %s", key)
					}
				}
				if _, present := fields["extra"]; present != (len(want) > 0) {
					t.Error("incorrect presence of exported extra")
				}
				assertFeedExportFields(t, extra, want)
			})
		}
	}
}

func TestXhttpNoPaddingFeedExport(t *testing.T) {
	const settings = `{"path":"/fixture","host":"fixture.invalid","mode":"packet-up","xPaddingBytes":"",
		"xPaddingObfsMode":false,"scMinPostsIntervalMs":"5-15","headers":{"X-Box":"sample"}}`
	want := map[string]any{"scMinPostsIntervalMs": "5-15", "headers": map[string]any{"X-Box": "sample"}}
	for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
		t.Run(string(protocol), func(t *testing.T) {
			fields, extra := feedExportLinkFields(t, protocol, feedExportXhttpLink(protocol, settings))
			if _, present := fields["x_padding_bytes"]; present {
				t.Error("no padding should be needed to export client fields")
			}
			assertFeedExportFields(t, extra, want)
		})
	}
}

func TestXhttpStockFeedExport(t *testing.T) {
	const settings = `"path":"/fixture","host":"fixture.invalid","mode":"packet-up","xPaddingBytes":""`
	const query = `host=fixture.invalid&mode=packet-up&path=%2Ffixture&security=none&type=xhttp#fixture`
	// This is the serialized V1 VMess payload for the same stock fixture.
	const vmessJSON = `{
  "add": "feed.invalid",
  "host": "fixture.invalid",
  "id": "fixture-id",
  "mode": "packet-up",
  "net": "xhttp",
  "path": "/fixture",
  "port": 443,
  "ps": "fixture",
  "scy": "auto",
  "tls": "none",
  "type": "none",
  "v": "2"
}`
	for _, tc := range []struct {
		protocol model.Protocol
		legacy   string
	}{
		{model.VLESS, "vless://fixture-id@feed.invalid:443?encryption=none&" + query},
		{model.Trojan, "trojan://fixture-password@feed.invalid:443?" + query},
		{model.VMESS, "vmess://" + base64.StdEncoding.EncodeToString([]byte(vmessJSON))},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			for _, defaults := range []string{
				`,"scMaxEachPostBytes":1000000,"scMinPostsIntervalMs":"0","uplinkChunkSize":"0"`,
				`,"scMaxEachPostBytes":"1000000","scMinPostsIntervalMs":0,"uplinkChunkSize":0`,
			} {
				if feedExportXhttpLink(tc.protocol, "{"+settings+defaults+"}") != tc.legacy {
					t.Error("stock XHTTP values changed the V1 encoded link")
				}
			}
		})
	}
}

func TestXhttpNamedEmptyHeaderFeedExport(t *testing.T) {
	const routing = `"path":"/fixture","host":"fixture.invalid","mode":"packet-up","xPaddingBytes":""`
	const headers = `"headers":{"X-Flag":"","X-Test":"ok"}`
	want := map[string]any{"headers": map[string]any{"X-Flag": "", "X-Test": "ok"}}
	for _, tc := range []struct{ name, fields string }{
		{"outer", headers},
		{"nested", `"headers":{"X-Top":"outer"},"extra":{` + headers + `}`},
	} {
		for _, protocol := range []model.Protocol{model.VLESS, model.Trojan, model.VMESS} {
			t.Run(tc.name+"/"+string(protocol), func(t *testing.T) {
				_, extra := feedExportLinkFields(t, protocol, feedExportXhttpLink(protocol, "{"+routing+","+tc.fields+"}"))
				assertFeedExportFields(t, extra, want)
			})
		}
	}
}

func seedFeedExportInbound(t *testing.T, protocol model.Protocol, settings, stream string) {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "feed.db")); err != nil {
		t.Fatalf("init fixture DB: %v", err)
	}
	resetInboundsCache()
	db := database.GetDB()
	conn, err := db.DB()
	if err != nil {
		t.Fatalf("open fixture DB: %v", err)
	}
	t.Cleanup(func() {
		resetInboundsCache()
		if err := conn.Close(); err != nil {
			t.Errorf("close fixture DB: %v", err)
		}
	})
	inbound := model.Inbound{
		UserId: 1, Protocol: protocol, Enable: true, Listen: "127.0.0.1",
		Port: 1443, PublicPort: 9443, Remark: "fixture", Tag: "fixture",
		Settings: settings, StreamSettings: stream,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatalf("insert fixture inbound: %v", err)
	}
}

func TestJSONExternalProxyFeedExport(t *testing.T) {
	const explicit = `,"externalProxy":[
		{"dest":"cdn-z.invalid","port":8443,"forceTls":"same","remark":"first"},
		{"dest":"cdn-a.invalid","port":10443,"forceTls":"same","remark":"second"}]`
	type destination struct {
		Address string `json:"address"`
		Port    int    `json:"port"`
	}
	explicitDestinations := []destination{{"cdn-z.invalid", 8443}, {"cdn-a.invalid", 10443}}
	for _, tc := range []struct {
		name     string
		external string
		override bool
		vpnName  string
		want     []destination
	}{
		{"explicit_override", explicit, true, "vpn.example.com", explicitDestinations},
		{"explicit_without_override", explicit, false, "vpn.example.com", explicitDestinations},
		{"fallback_vpn_name", "", true, "vpn.example.com", []destination{{"vpn.example.com", 9443}}},
		{"fallback_edge", `,"externalProxy":[]`, true, "", []destination{{"192.0.2.10", 9443}}},
		{"fallback_request_host", "", false, "vpn.example.com", []destination{{"panel.invalid", 9443}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedFeedExportInbound(t, model.VLESS, `{"clients":[`+feedExportClient+`]}`,
				`{"network":"tcp","security":"none"`+tc.external+`}`)
			var settings service.SettingService
			for _, err := range []error{
				settings.SetProxyOverrideHost("192.0.2.10"),
				settings.SetProxyOverrideEnable(tc.override),
				settings.SetVPNName(tc.vpnName),
			} {
				if err != nil {
					t.Fatalf("set fixture host options: %v", err)
				}
			}

			svc := NewSubJsonService("", "", "", "", NewSubService(false, "-io", ""))
			raw, _, err := svc.GetJson("fixture-sub", "panel.invalid")
			if err != nil {
				t.Fatalf("GetJson: %v", err)
			}
			configs := []json.RawMessage{json.RawMessage(raw)}
			if len(tc.want) > 1 && json.Unmarshal([]byte(raw), &configs) != nil {
				t.Fatal("expected an ordered list of JSON configs")
			}
			if len(configs) != len(tc.want) {
				t.Fatalf("config count = %d, want %d", len(configs), len(tc.want))
			}
			for i, data := range configs {
				var config struct {
					Outbounds []struct {
						Protocol string `json:"protocol"`
						Settings struct {
							Vnext []destination `json:"vnext"`
						} `json:"settings"`
					} `json:"outbounds"`
				}
				if json.Unmarshal(data, &config) != nil || len(config.Outbounds) == 0 {
					t.Fatalf("config %d has no JSON outbounds", i)
				}
				outbound := config.Outbounds[0]
				if outbound.Protocol != "vless" || len(outbound.Settings.Vnext) != 1 {
					t.Fatalf("config %d has no expected VLESS destination", i)
				}
				got := outbound.Settings.Vnext[0]
				if got.Address != tc.want[i].Address {
					t.Errorf("config %d: incorrect outbound address", i)
				}
				if got.Port != tc.want[i].Port {
					t.Errorf("config %d: incorrect outbound port", i)
				}
			}
		})
	}
}

func TestClashVLESSEncryptionFeedExport(t *testing.T) {
	const opaque = "mlkem768x25519plus.fixture-not-a-key"
	const configured = `,"encryption":"` + opaque + `"`
	for _, tc := range []struct {
		name       string
		protocol   model.Protocol
		encryption string
		want       string
	}{
		{"configured", model.VLESS, configured, opaque},
		{"none", model.VLESS, `,"encryption":"none"`, ""},
		{"empty", model.VLESS, `,"encryption":""`, ""},
		{"omitted", model.VLESS, "", ""},
		{"other_protocol", model.VMESS, configured, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedFeedExportInbound(t, tc.protocol, `{"clients":[`+feedExportClient+`]`+tc.encryption+`}`,
				`{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"none"}}}`)
			svc := NewSubClashService(NewSubService(false, "-i", ""))
			raw, _, err := svc.GetClash("fixture-sub", "panel.invalid")
			if err != nil {
				t.Fatalf("GetClash: %v", err)
			}
			var config ClashConfig
			if yaml.Unmarshal([]byte(raw), &config) != nil || len(config.Proxies) != 1 {
				t.Fatal("expected one proxy in Clash YAML")
			}
			proxy := config.Proxies[0]
			if proxy["type"] != string(tc.protocol) || proxy["udp"] != true {
				t.Fatal("expected the original proxy type and UDP flag")
			}
			got, present := proxy["encryption"]
			if tc.want == "" {
				if present {
					t.Error("unexpected encryption field")
				}
			} else if !present || got != tc.want {
				t.Error("configured value not exported as encryption")
			}
			if _, present := proxy["packet-encoding"]; present {
				t.Error("unexpected packet-encoding field")
			}
		})
	}
}
