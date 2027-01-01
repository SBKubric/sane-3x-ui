package sub

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coinman-dev/3ax-ui/v2/database"
	"github.com/coinman-dev/3ax-ui/v2/database/model"
)

// Oracle: the managed pair must equal what the legacy subscription code makes
// of an equivalent, independently built stored inbound. The legacy fixture is
// derived from the approval and material fields of pairTestFixture only, never
// from managed output. Failures report booleans, never link or config text.

const (
	oracleSubID = "oracle-sub-0001"
	oracleEmail = "oracle-opaque-0001"
)

// oracleLegacyInbound builds the stored inbound a legacy operator would
// create for the same public edge.
func oracleLegacyInbound(t *testing.T, a PairApproval, m PairMaterial) *model.Inbound {
	t.Helper()
	settings, err := json.Marshal(map[string]any{
		"clients": []map[string]any{{
			"id": m.ClientID, "email": oracleEmail, "enable": true, "subId": oracleSubID,
		}},
		"decryption": "none",
	})
	if err != nil {
		t.Fatal("marshal legacy settings")
	}
	stream, err := json.Marshal(map[string]any{
		"network":     "tcp",
		"security":    "tls",
		"tcpSettings": map[string]any{},
		"tlsSettings": map[string]any{
			"serverName": m.ServerName,
			"alpn":       m.ALPN,
			"settings":   map[string]any{"fingerprint": m.Fingerprint},
		},
	})
	if err != nil {
		t.Fatal("marshal legacy stream")
	}
	return &model.Inbound{
		Id: 1, Listen: "", Port: a.EdgePort, Protocol: model.VLESS, Tag: "oracle-legacy-in",
		Remark: a.DisplayName, Enable: true,
		Settings: string(settings), StreamSettings: string(stream), Sniffing: "{}",
	}
}

func oraclePair(t *testing.T, label string) (ProfilePair, PairApproval, PairMaterial) {
	t.Helper()
	adapter, approval, material, now := pairTestFixture(t, label)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("oracle context has no deadline")
	}
	pair, err := PrepareManagedPair(ctx, adapter, approval,
		func(context.Context, PairApproval) (PairMaterial, error) { return material, nil }, now)
	if err != nil {
		t.Fatal("managed pair was not produced")
	}
	return pair, approval, material
}

func oracleCompare(t *testing.T, label string) {
	t.Helper()
	pair, approval, material := oraclePair(t, label)

	resetInboundsCache()
	t.Cleanup(resetInboundsCache)
	if err := database.InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatal("init database")
	}
	t.Cleanup(func() { database.CloseDB() })
	if err := database.GetDB().Create(oracleLegacyInbound(t, approval, material)).Error; err != nil {
		t.Fatal("store legacy inbound")
	}

	svc := NewSubService(false, "-i", "")
	links, _, _, err := svc.GetSubs(oracleSubID, approval.EdgeHost)
	if err != nil || len(links) != 1 {
		t.Fatal("legacy links unavailable or not exactly one")
	}
	configs, _, err := NewSubJsonService("", "", "", "", svc).GetConfigs(oracleSubID, approval.EdgeHost)
	if err != nil || len(configs) != 1 {
		t.Fatal("legacy configs unavailable or not exactly one")
	}
	if pair.Link != links[0] {
		t.Error("managed link differs from legacy link")
	}
	if pair.JSON != configs[0] {
		t.Error("managed JSON differs from legacy config")
	}
	if strings.Contains(pair.Link, oracleEmail) || strings.Contains(pair.JSON, oracleEmail) || strings.Contains(pair.Link, oracleSubID) || strings.Contains(pair.JSON, oracleSubID) {
		t.Error("managed output carries legacy client data")
	}
	if strings.Contains(pair.Link, "encryption=") {
		t.Error("managed link carries an encryption parameter")
	}
}

func TestManagedPairLegacyDefault(t *testing.T) { oracleCompare(t, "A") }

func TestManagedPairLegacyRoute(t *testing.T) { oracleCompare(t, "B") }

// oracleRoute serves the legacy /json/ route in process (no outbound traffic)
// with the host override pinned to the approved edge, and checks that the one
// config it answers with matches the managed pair's endpoint fields.
func oracleRoute(t *testing.T, label string) {
	t.Helper()
	pair, approval, material := oraclePair(t, label)

	resetInboundsCache()
	t.Cleanup(resetInboundsCache)
	engine := newTunTestServer(t, map[string]string{
		"remarkModel":         "-i",
		"subShowInfo":         "false",
		"subEncrypt":          "false",
		"subJsonEnable":       "true",
		"subJsonPath":         "/json/",
		"proxyOverrideEnable": "true",
		"proxyOverrideHost":   approval.EdgeHost,
	})
	if err := database.GetDB().Create(oracleLegacyInbound(t, approval, material)).Error; err != nil {
		t.Fatal("store legacy inbound")
	}
	resetInboundsCache()

	rec := getTun(t, engine, "/json/"+oracleSubID, nil)
	if rec.Code != http.StatusOK {
		t.Fatal("legacy json route did not answer 200")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Error("route content type is not text/plain; charset=utf-8")
	}
	if len(rec.Header().Values("Subscription-Userinfo")) != 1 {
		t.Error("route does not carry exactly one Subscription-Userinfo")
	}
	if rec.Body.String() != pair.JSON {
		t.Error("route body differs byte for byte from the managed JSON")
	}
	if strings.Contains(rec.Body.String(), oracleEmail) || strings.Contains(rec.Body.String(), oracleSubID) {
		t.Error("route body carries raw legacy client data")
	}
	var cfg struct {
		Remarks   string `json:"remarks"`
		Outbounds []struct {
			Protocol string `json:"protocol"`
			Tag      string `json:"tag"`
			Settings struct {
				Vnext []struct {
					Address string `json:"address"`
					Port    int    `json:"port"`
					Users   []struct {
						ID string `json:"id"`
					} `json:"users"`
				} `json:"vnext"`
			} `json:"settings"`
			StreamSettings struct {
				Security    string `json:"security"`
				TLSSettings struct {
					ServerName string `json:"serverName"`
				} `json:"tlsSettings"`
			} `json:"streamSettings"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal("legacy route body is not one JSON object")
	}
	proxies := 0
	for _, ob := range cfg.Outbounds {
		if ob.Tag != "proxy" {
			continue
		}
		proxies++
		if ob.Protocol != "vless" || len(ob.Settings.Vnext) != 1 || len(ob.Settings.Vnext[0].Users) != 1 {
			t.Fatal("route proxy outbound has an unexpected shape")
		}
		v := ob.Settings.Vnext[0]
		if v.Address != approval.EdgeHost || v.Port != approval.EdgePort || v.Users[0].ID != material.ClientID {
			t.Error("route endpoint differs from the approval")
		}
		if ob.StreamSettings.Security != "tls" || ob.StreamSettings.TLSSettings.ServerName != material.ServerName {
			t.Error("route TLS differs from the material")
		}
	}
	if proxies != 1 {
		t.Fatal("route config does not have exactly one proxy outbound")
	}
	if cfg.Remarks != approval.DisplayName {
		t.Error("route remark is not exactly the display name")
	}

	// The managed object has the same endpoint fields.
	var managed struct {
		Outbounds []struct {
			Tag      string `json:"tag"`
			Settings struct {
				Vnext []struct {
					Address string `json:"address"`
					Port    int    `json:"port"`
				} `json:"vnext"`
			} `json:"settings"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(pair.JSON), &managed); err != nil {
		t.Fatal("managed JSON is not one object")
	}
	ok := false
	for _, ob := range managed.Outbounds {
		if ob.Tag == "proxy" && len(ob.Settings.Vnext) == 1 &&
			ob.Settings.Vnext[0].Address == approval.EdgeHost && ob.Settings.Vnext[0].Port == approval.EdgePort {
			ok = true
		}
	}
	if !ok {
		t.Error("managed proxy endpoint differs from the approval")
	}
}

func TestManagedPairLegacyRouteJSONDefault(t *testing.T) { oracleRoute(t, "A") }

func TestManagedPairLegacyRouteJSONRoute(t *testing.T) { oracleRoute(t, "B") }
