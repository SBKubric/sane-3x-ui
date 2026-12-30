package service

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/database"
	"github.com/coinman-dev/3ax-ui/v2/xray"
	"github.com/xtls/xray-core/infra/conf"
)

func TestRuntimeOutboundCompat(t *testing.T) {
	settings := initOutboundCompatDB(t)
	const route = `{"rules":[{"type":"field","network":"tcp,udp","outboundTag":"proxy"}]}`

	for _, tc := range []struct{ protocol, settings string }{
		{"freedom", `{}`},
		{"vmess", `{"vnext":[{"address":"192.0.2.1","port":443,"users":[{"id":"00000000-0000-4000-8000-000000000001","security":"auto"}]}]}`},
		{"vless", `{"vnext":[{"address":"192.0.2.1","port":443,"users":[{"id":"00000000-0000-4000-8000-000000000001","encryption":"none"}]}]}`},
		{"trojan", `{"servers":[{"address":"192.0.2.1","port":443,"password":"fixture-password"}]}`},
		{"shadowsocks", `{"servers":[{"address":"192.0.2.1","port":443,"method":"aes-128-gcm","password":"fixture-password"}]}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			const transport = `{"security":"tls","tlsSettings":{"serverName":"proxy.example.invalid"}}`
			template := `{"outbounds":[{"tag":"proxy","protocol":"` + tc.protocol + `","settings":` + tc.settings + `,"streamSettings":` + transport + `}],"routing":` + route + `}`
			if err := settings.setString("xrayTemplateConfig", template); err != nil {
				t.Fatal(err)
			}
			cfg, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			if string(cfg.RouterConfig) != route {
				t.Fatal("runtime projection changed routing")
			}
			stored, err := settings.GetXrayConfigTemplate()
			if err != nil || stored != template {
				t.Fatalf("stored template changed (error: %v)", err)
			}
			assertPinnedOutboundCompatConfig(t, cfg)
		})
	}
}

func TestRuntimePreflightOutboundCompat(t *testing.T) {
	settings := initOutboundCompatDB(t)
	const template = `{"outbounds":[{"tag":"fixture-tag","protocol":"shadowsocks","settings":{"servers":[{"address":"192.0.2.1","port":443,"method":"2022-blake3-aes-128-gcm","password":"fixture-password","uot":true,"UoTVersion":2}]}}]}`
	if err := settings.setString("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}

	// AddTraffic clears this list even with an empty database. The handle is never started.
	proc := xray.NewProcess(&xray.Config{})
	proc.SetOnlineClients([]string{"fixture-online"})
	previous := procPtr.Swap(proc)
	t.Cleanup(func() { procPtr.Store(previous) })

	cfg, err := (&XrayService{}).GetXrayConfig()
	if cfg != nil || err == nil || !strings.Contains(err.Error(), "UoT") {
		t.Errorf("want no runtime config and an explicit UoT diagnostic, got config=%t err=%v", cfg != nil, err)
	} else {
		assertOutboundCompatRedacted(t, err)
	}
	if !slices.Equal(proc.GetOnlineClients(), []string{"fixture-online"}) {
		t.Error("pre-config traffic maintenance ran before rejecting incompatible outbounds")
	}
	stored, readErr := settings.GetXrayConfigTemplate()
	if readErr != nil || stored != template {
		t.Fatalf("stored template changed (error: %v)", readErr)
	}
}

func TestSelfTestConfigOutboundCompat(t *testing.T) {
	const legacy = `{"tag":"proxy","protocol":"trojan","settings":{"servers":[{"address":"192.0.2.1","port":443,"password":"fixture-password","metadata":9007199254740993}]},"streamSettings":{"security":"tls","tlsSettings":{"serverName":"proxy.example.invalid"}},"mux":{"enabled":false}}`
	const wg = `{"tag":"dependency","protocol":"wireguard","settings":{"secretKey":"0000000000000000000000000000000000000000000000000000000000000000","noKernelTun":false,"mtu":1420,"metadata":9007199254740995}}`
	const selected = `{"tag":"proxy","protocol":"trojan"}`
	for _, tc := range []struct{ name, outbound, all string }{
		{"single", legacy, ""},
		{"null-list", legacy, "null"},
		{"empty-list", legacy, " [ ] "},
		{"all-outbounds", selected, `[` + wg + `,` + legacy + `]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Run the same preparation used by TestOutbound, with no ports opened.
			cfg, failed, err := (&OutboundService{}).prepareOutboundTestConfig(tc.outbound, tc.all)
			if cfg == nil || failed != nil || err != nil {
				t.Fatalf("self-test preflight did not produce a config: result=%+v err=%v", failed, err)
			}
			cfg.InboundConfigs[0].Port = 1080 // a synthetic port; do not bind it
			const route = `{"domainStrategy":"AsIs","rules":[{"network":"tcp,udp","outboundTag":"proxy","type":"field"}]}`
			if string(cfg.RouterConfig) != route {
				t.Fatalf("self-test routing changed: %s", cfg.RouterConfig)
			}
			var outbounds []struct {
				Tag            string                     `json:"tag"`
				Settings       map[string]json.RawMessage `json:"settings"`
				StreamSettings json.RawMessage            `json:"streamSettings"`
				Mux            json.RawMessage            `json:"mux"`
			}
			if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
				t.Fatal(err)
			}
			index := 0
			if tc.name == "all-outbounds" {
				if len(outbounds) != 2 || outbounds[0].Tag != "dependency" {
					t.Fatal("self-test did not retain the ordered dependency")
				}
				settings := outbounds[0].Settings
				if string(settings["noKernelTun"]) != "true" || string(settings["mtu"]) != "1420" || string(settings["metadata"]) != "9007199254740995" {
					t.Fatal("WireGuard test flag or unrelated fields changed unexpectedly")
				}
				index = 1
			} else if len(outbounds) != 1 {
				t.Fatalf("self-test fallback produced %d outbounds; want 1", len(outbounds))
			}
			outbound := outbounds[index]
			if outbound.Tag != "proxy" || outbound.Settings["servers"] != nil || string(outbound.Settings["password"]) != `"fixture-password"` || string(outbound.Settings["metadata"]) != "9007199254740993" ||
				string(outbound.Mux) != `{"enabled":false}` || string(outbound.StreamSettings) != `{"security":"tls","tlsSettings":{"serverName":"proxy.example.invalid"}}` {
				t.Fatal("self-test projection changed non-legacy data")
			}
			assertPinnedOutboundCompatConfig(t, cfg)
		})
	}
}

func TestSelfTestPreflightOutboundCompat(t *testing.T) {
	// The path cannot host a config or an executable, even if preflight regresses.
	t.Setenv("XUI_BIN_FOLDER", filepath.Join(t.TempDir(), "not-created"))
	const safe = `{"tag":"fixture-tag","protocol":"freedom","settings":{}}`
	const ambiguous = `[{"tag":"fixture-tag","protocol":"trojan","settings":{"servers":[{"address":"192.0.2.1","password":"fixture-password"},{"address":"192.0.2.2"}]}}]`
	const uot = `{"tag":"fixture-tag","protocol":"shadowsocks","settings":{"servers":[{"address":"192.0.2.1","port":443,"method":"2022-blake3-aes-128-gcm","password":"fixture-password","uot":true}]}}`
	const plain = `{"tag":"fixture-tag","protocol":"trojan","settings":{"address":"panel.example.com","port":443,"password":"fixture-password"}}`
	const direct = `{"tag":"direct","protocol":"freedom"}`
	for _, tc := range []struct{ name, outbound, all, diagnostic string }{
		{"bad-all-outbounds", safe, ambiguous, "one endpoint"},
		{"active-uot-single", uot, "", "UoT"},
		{"plaintext-single", plain, "", "requires TLS"},
		{"plaintext-dependency", direct, `[` + direct + `,` + plain + `]`, "outbounds[1]: trojan outbound to a non-private endpoint requires TLS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := (&OutboundService{}).TestOutbound(tc.outbound, "https://fixture.invalid", tc.all)
			if result != nil || err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("self-test did not propagate preflight error %q: result=%+v err=%v", tc.diagnostic, result, err)
			}
			assertOutboundCompatRedacted(t, err)
		})
	}
}

func TestTransportHandoffOutboundCompat(t *testing.T) {
	settings := initOutboundCompatDB(t)
	service := &XrayService{}
	self := &OutboundService{}
	proc := xray.NewProcess(&xray.Config{}) // only observe maintenance, never start it
	previous := procPtr.Swap(proc)
	t.Cleanup(func() { procPtr.Store(previous) })

	const tls = `{"network":"tcp","security":"TLS","tlsSettings":{"serverName":"panel.example.com"}}`
	const plain = `{"network":"tcp","security":"none","tlsSettings":{"serverName":"panel.example.com"}}`
	for _, tc := range []struct {
		name, protocol, address, stream string
		legacy, reject                  bool
	}{
		{"vless-legacy-public-name", "vless", "panel.example.com", "", true, true},
		{"trojan-legacy-public-name", "trojan", "panel.example.com", plain, true, true},
		{"vless-flat-documentation-ip", "vless", "192.0.2.1", plain, false, true},
		{"trojan-flat-documentation-ip", "trojan", "2001:db8::1", "", false, true},
		{"vless-flat-public-tls", "vless", "panel.example.com", tls, false, false},
		{"trojan-legacy-public-tls", "trojan", "panel.example.com", tls, true, false},
		{"vless-legacy-private-ip", "vless", "10.20.30.40", plain, true, false},
		{"trojan-flat-loopback", "trojan", "[::1]", "", false, false},
		{"vless-flat-private-name", "vless", "S01.LAN.", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := `"address":"` + tc.address + `","port":2443`
			var credentials, nested string
			if tc.protocol == "vless" {
				credentials = `"id":"00000000-0000-4000-8000-000000000001","encryption":"none"`
				nested = `{"vnext":[{` + endpoint + `,"users":[{` + credentials + `}]}]}`
			} else {
				credentials = `"password":"fixture-password"`
				nested = `{"servers":[{` + endpoint + `,` + credentials + `}]}`
			}
			const prefix = `{"tag":"fixture-tag","metadata":9007199254740993,"protocol":`
			head := prefix + `"` + tc.protocol + `","settings":`
			tail := "}"
			if tc.stream != "" {
				tail = `,"streamSettings":` + tc.stream + tail
			}
			flat := head + `{` + endpoint + `,` + credentials + `}` + tail
			single := flat
			if tc.legacy {
				single = head + nested + tail
			}
			// Independently pin which literal inputs the in-module reader refuses.
			var pinned conf.OutboundDetourConfig
			if err := json.Unmarshal([]byte(flat), &pinned); err != nil {
				t.Fatal(err)
			}
			if _, err := pinned.Build(); tc.reject && (err == nil || !strings.Contains(err.Error(), "without TLS")) || !tc.reject && err != nil {
				t.Fatalf("fixture disagrees with pinned reader: %v", err)
			}

			template := `{"outbounds":[` + single + `]}`
			if err := settings.setString("xrayTemplateConfig", template); err != nil {
				t.Fatal(err)
			}
			for _, handoff := range []string{"template", "single", "all-with-dependency"} {
				t.Run(handoff, func(t *testing.T) {
					var cfg *xray.Config
					var err error
					var failed *TestOutboundResult
					index := 0
					const stillOnline = "fixture-online"
					switch handoff {
					case "template":
						proc.SetOnlineClients([]string{stillOnline})
						cfg, err = service.GetXrayConfig()
						if tc.reject && !slices.Equal(proc.GetOnlineClients(), []string{stillOnline}) {
							t.Error("traffic maintenance ran before the transport refusal")
						}
					case "single":
						cfg, failed, err = self.prepareOutboundTestConfig(single, "")
					case "all-with-dependency":
						const direct = `{"tag":"direct","protocol":"freedom"}`
						cfg, failed, err = self.prepareOutboundTestConfig(direct, `[`+direct+`,`+single+`]`)
						index = 1
					}
					if stored, readErr := settings.GetXrayConfigTemplate(); stored != template || readErr != nil {
						t.Fatalf("stored template changed (error: %v)", readErr)
					}
					if failed != nil {
						t.Fatalf("unexpected self-test failure category: %+v", failed)
					}
					if tc.reject {
						if cfg != nil || err == nil || !strings.Contains(err.Error(), "TLS") {
							t.Fatalf("want early transport refusal, got config=%t err=%v", cfg != nil, err)
						}
						assertOutboundCompatRedacted(t, err)
						if strings.Contains(err.Error(), tc.address) || strings.Contains(err.Error(), "00000000-0000-") {
							t.Fatal("transport diagnostic disclosed fixture data")
						}
						return
					}
					if cfg == nil || err != nil {
						t.Fatalf("admissible transport was refused: %v", err)
					}
					var entries []struct {
						Tag            string                     `json:"tag"`
						Settings       map[string]json.RawMessage `json:"settings"`
						StreamSettings json.RawMessage            `json:"streamSettings"`
						Metadata       json.RawMessage            `json:"metadata"`
					}
					if err := json.Unmarshal(cfg.OutboundConfigs, &entries); err != nil || len(entries) != index+1 {
						t.Fatalf("wrong test config list: %v", err)
					}
					e := entries[index]
					if e.Tag != "fixture-tag" || string(e.Settings["address"]) != `"`+tc.address+`"` || string(e.StreamSettings) != tc.stream || string(e.Metadata) != "9007199254740993" {
						t.Fatal("transport preflight changed the endpoint, stream or sibling fields")
					}
					if handoff != "template" {
						cfg.InboundConfigs[0].Port = 1080 // only feed the reader, no listener
					}
					assertPinnedOutboundCompatConfig(t, cfg)
				})
			}
		})
	}
}

func TestReviewedHandoffsOutboundCompat(t *testing.T) {
	settings := initOutboundCompatDB(t)
	runtime, self := &XrayService{}, &OutboundService{}
	proc := xray.NewProcess(&xray.Config{}) // only observe traffic maintenance
	prior := procPtr.Swap(proc)
	t.Cleanup(func() { procPtr.Store(prior) })

	const direct = `{"tag":"direct","protocol":"freedom"}`
	const socks = `{"tag":"fixture-tag","protocol":"socks",`
	const nestedSocks = `{"servers":[{"address":"192.0.2.1","port":1080}]}`
	const flatSocks = `{"address":"192.0.2.2","port":1080}`
	const vless = `{"tag":"fixture-tag","protocol":"vless","streamSettings":{"security":"tls"},"settings":{`
	const vmess = `{"tag":"fixture-tag","protocol":"vmess","settings":{`
	const endpoint = `"address":"192.0.2.1","port":443`
	const id = `"id":"00000000-0000-4000-8000-000000000001"`
	const nestedVless = `"vnext":[{` + endpoint + `,"users":[{` + id + `,"encryption":"none"}]}]`
	const nestedVmess = `"vnext":[{` + endpoint + `,"users":[{` + id + `}]}]`
	const reverse = `{"tag":"fixture-reverse"}`
	const native = `{"xudpMaxInnerConns":2}`
	for _, tc := range []struct{ name, profile, refusal, wantReverse, wantMultiplex string }{
		{"folded-legacy-first", socks + `"settings":` + nestedSocks + `,"Settings":` + flatSocks + `}`, "duplicate", "", ""},
		{"folded-flat-first", socks + `"settings":` + flatSocks + `,"Settings":` + nestedSocks + `}`, "duplicate", "", ""},
		{"exact-legacy-first", socks + `"settings":` + nestedSocks + `,"settings":` + flatSocks + `}`, "duplicate", "", ""},
		{"exact-flat-first", socks + `"settings":` + flatSocks + `,"settings":` + nestedSocks + `}`, "duplicate", "", ""},
		{"empty-reverse", vless + nestedVless + `,"reverse":{}}}`, "reverse", "", ""},
		{"named-reverse", vless + nestedVless + `,"reverse":` + reverse + `}}`, "reverse", "", ""},
		{"legacy-mux", vmess + nestedVmess + `},"mux":{"enabled":true,"concurrency":8}}`, "mux.enabled", "", ""},
		{"flat-mux", socks + `"settings":` + flatSocks + `,"mux":{"enabled":true,"concurrency":-1,"xudpConcurrency":8}}`, "mux.enabled", "", ""},
		{"active-sibling-multiplex", vmess + nestedVmess + `,"multiplex":` + native + `}}`, "multiplex", "", ""},
		{"invalid-sibling-multiplex", vless + nestedVless + `,"multiplex":{"xudpProxyUDP443":"fixture-invalid"}}}`, "multiplex", "", ""},
		{"inert-legacy-reverse", vless + nestedVless + `,"reverse":null}}`, "", "null", ""},
		{"inert-legacy-multiplex", vmess + nestedVmess + `,"multiplex":{}},"mux":{"enabled":false}}`, "", "", "{}"},
		{"flat-reverse-and-native-multiplex", vless + endpoint + `,` + id + `,"encryption":"none","reverse":` + reverse + `,"multiplex":` + native + `}}`, "", reverse, native},
	} {
		t.Run(tc.name, func(t *testing.T) {
			all := `[` + direct + `,` + tc.profile + `]`
			template := `{"outbounds":` + all + `}`
			if err := settings.setString("xrayTemplateConfig", template); err != nil {
				t.Fatal(err)
			}
			for _, handoff := range []string{"template", "single", "all-with-dependency"} {
				t.Run(handoff, func(t *testing.T) {
					var cfg *xray.Config
					var failed *TestOutboundResult
					var err error
					indexMark := "outbounds[1]"
					switch handoff {
					case "template":
						proc.SetOnlineClients([]string{"fixture-online"})
						cfg, err = runtime.GetXrayConfig()
						if tc.refusal != "" && !slices.Equal(proc.GetOnlineClients(), []string{"fixture-online"}) {
							t.Error("traffic maintenance ran before the compatibility refusal")
						}
					case "single":
						indexMark = "outbounds[0]"
						cfg, failed, err = self.prepareOutboundTestConfig(tc.profile, "")
					case "all-with-dependency":
						cfg, failed, err = self.prepareOutboundTestConfig(direct, all)
					}
					if stored, readErr := settings.GetXrayConfigTemplate(); stored != template || readErr != nil {
						t.Fatalf("stored template changed (error: %v)", readErr)
					}
					if tc.refusal != "" {
						if cfg != nil || failed != nil || err == nil || !strings.Contains(err.Error(), tc.refusal) || !strings.Contains(err.Error(), indexMark) {
							t.Fatalf("want indexed %s refusal with no config, got config=%t result=%+v err=%v", tc.refusal, cfg != nil, failed, err)
						}
						assertOutboundCompatRedacted(t, err)
						if strings.Contains(err.Error(), "fixture-") || strings.Contains(err.Error(), "192.0.2.") {
							t.Fatal("diagnostic disclosed fixture data")
						}
						return
					}
					if cfg == nil || failed != nil || err != nil {
						t.Fatalf("admissible settings were refused: result=%+v err=%v", failed, err)
					}
					var out []struct{ Settings map[string]json.RawMessage }
					if err := json.Unmarshal(cfg.OutboundConfigs, &out); err != nil || len(out) == 0 {
						t.Fatalf("missing projected outbounds: %v", err)
					}
					options := out[len(out)-1].Settings
					if string(options["reverse"]) != tc.wantReverse || string(options["multiplex"]) != tc.wantMultiplex {
						t.Fatal("admissible reverse or multiplex was rewritten")
					}
					if handoff != "template" {
						cfg.InboundConfigs[0].Port = 1080 // no socket is opened
					}
					assertPinnedOutboundCompatConfig(t, cfg)
				})
			}
		})
	}
}

func TestFailedRestartRetainsManualStopOutboundCompat(t *testing.T) {
	settings := initOutboundCompatDB(t)
	// Use a failure already guaranteed on the previous tree, so RestartXray
	// cannot reach the process boundary even during the RED run.
	if err := settings.setString("xrayTemplateConfig", `{`); err != nil {
		t.Fatal(err)
	}
	previousMarker := isManuallyStopped.Load()
	previousProcess := procPtr.Swap(nil)
	t.Cleanup(func() {
		isManuallyStopped.Store(previousMarker)
		procPtr.Store(previousProcess)
	})
	for _, tc := range []struct {
		name     string
		manually bool
	}{{"manually-stopped", true}, {"not-manually-stopped", false}} {
		t.Run(tc.name, func(t *testing.T) {
			isManuallyStopped.Store(tc.manually)
			service := &XrayService{}
			if err := service.RestartXray(true); err == nil || !strings.Contains(err.Error(), "invalid Xray configuration template JSON") {
				t.Fatalf("restart did not return the guaranteed preflight failure: %v", err)
			}
			if isManuallyStopped.Load() != tc.manually || service.DidXrayCrash() != !tc.manually || currentProcess() != nil {
				t.Fatal("failed preflight changed process or manual-stop state")
			}
		})
	}
}

func assertPinnedOutboundCompatConfig(t *testing.T, cfg *xray.Config) {
	t.Helper()
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var pinned conf.Config
	if err := json.Unmarshal(encoded, &pinned); err != nil {
		t.Fatalf("pinned reader could not decode config: %v", err)
	}
	if _, err := pinned.Build(); err != nil {
		t.Fatalf("pinned reader refused config: %v", err)
	}
}

func assertOutboundCompatRedacted(t *testing.T, err error) {
	t.Helper()
	for _, fixture := range []string{"fixture-tag", "fixture-password", "192.0.2.1", "panel.example.com"} {
		if strings.Contains(err.Error(), fixture) {
			t.Errorf("compatibility diagnostic disclosed fixture data: %v", err)
		}
	}
}

func initOutboundCompatDB(t *testing.T) *SettingService {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "outbound-compat.db")); err != nil {
		t.Fatal(err)
	}
	db, err := database.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return &SettingService{}
}
