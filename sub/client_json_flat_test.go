package sub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/database"
	"github.com/coinman-dev/3ax-ui/v2/database/model"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	flatTestSubPath  = "/feed/clients/"
	flatTestJSONPath = "/feed/configs/"
)

func flatClientJSONPanel(t *testing.T, enabled bool, mux string) http.Handler {
	t.Helper()
	return newTunTestServer(t, map[string]string{
		"subPath": flatTestSubPath, "subJsonPath": flatTestJSONPath,
		"subJsonEnable": strconv.FormatBool(enabled), "subJsonMux": mux, "subEncrypt": "true",
	})
}

func addFlatClientJSONInbound(t *testing.T, subID string, protocol model.Protocol, port int) model.Client {
	t.Helper()
	client := model.Client{
		ID: uuid.NewString(), Password: uuid.NewString(), Security: "auto",
		Email: uuid.NewString(), SubID: subID, Enable: true,
	}
	settings, err := json.Marshal(map[string]any{
		"clients": []model.Client{client}, "encryption": "none", "method": "aes-128-gcm",
	})
	if err != nil {
		t.Fatal("could not encode fixture settings")
	}
	inbound := &model.Inbound{
		Enable: true, Port: port, Protocol: protocol, Tag: client.Email, Remark: string(protocol),
		Settings:       string(settings),
		StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"alpn":["h2"],"settings":{"fingerprint":"chrome"}}}`,
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal("could not store fixture inbound")
	}
	return client
}

func TestPanelFlatClientJSONDedicated(t *testing.T) {
	testPanelFlatClientJSON(t, false)
}

func TestPanelFlatClientJSONList(t *testing.T) {
	testPanelFlatClientJSON(t, true)
}

type panelFlatClient struct {
	protocol   model.Protocol
	port       int
	credential string
}

func testPanelFlatClientJSON(t *testing.T, list bool) {
	t.Helper()
	h := flatClientJSONPanel(t, !list, "")
	manyID := uuid.NewString()
	var many []panelFlatClient
	for i, protocol := range []model.Protocol{model.VLESS, model.VMESS, model.Trojan, model.Shadowsocks} {
		port := 24401 + i
		oneID := uuid.NewString()
		oneClient := addFlatClientJSONInbound(t, oneID, protocol, port)
		manyClient := addFlatClientJSONInbound(t, manyID, protocol, port+10)
		one, group := panelFlatClient{protocol, port, oneClient.ID}, panelFlatClient{protocol, port + 10, manyClient.ID}
		if protocol == model.Trojan || protocol == model.Shadowsocks {
			one.credential, group.credential = oneClient.Password, manyClient.Password
		}
		t.Run(string(protocol), func(t *testing.T) {
			checkPanelFlatClientJSON(t, h, oneID, list, []panelFlatClient{one})
		})
		many = append(many, group)
	}
	t.Run("multiple", func(t *testing.T) {
		checkPanelFlatClientJSON(t, h, manyID, list, many)
	})
	if list {
		t.Run("disabled-dedicated-path", func(t *testing.T) {
			if w := getTun(t, h, flatTestJSONPath+manyID+"?xray=flat", nil); w.Code != http.StatusNotFound {
				t.Fatalf("flat selector exposed the disabled path (status %d)", w.Code)
			}
		})
	}
}

func checkPanelFlatClientJSON(t *testing.T, h http.Handler, subID string, list bool, want []panelFlatClient) {
	t.Helper()
	path, selector, contentType := flatTestJSONPath+subID, "?xray=flat", "text/plain; charset=utf-8"
	if list {
		path, selector, contentType = flatTestSubPath+subID+"?format=json", "&xray=flat", "application/json; charset=utf-8"
	}
	legacy := getTun(t, h, path, nil)
	flat := getTun(t, h, path+selector, nil)
	if legacy.Code != http.StatusOK || legacy.Header().Get("Content-Type") != contentType {
		t.Fatalf("legacy control has wrong status or content type (status %d)", legacy.Code)
	}
	if flat.Code != http.StatusOK || flat.Header().Get("Content-Type") != contentType {
		t.Fatalf("selected response has wrong status or content type (status %d)", flat.Code)
	}
	previous := panelFlatClientJSONProfiles(t, legacy.Body.Bytes(), list || len(want) > 1)
	projected := panelFlatClientJSONProfiles(t, flat.Body.Bytes(), list || len(want) > 1)
	if len(previous) != len(want) || len(projected) != len(want) {
		t.Fatal("response did not preserve the number of profiles")
	}
	for i, client := range want {
		checkPanelFlatClientJSONOutbound(t, previous[i], projected[i], client)
	}
	for _, key := range []string{"Subscription-Userinfo", "Profile-Title", "Profile-Update-Interval"} {
		if legacy.Header().Get(key) == "" || flat.Header().Get(key) != legacy.Header().Get(key) {
			t.Errorf("projection changed the %s header", key)
		}
	}
	if profileURL := legacy.Header().Get("Profile-Web-Page-Url"); profileURL == "" || flat.Header().Get("Profile-Web-Page-Url") != profileURL+selector {
		t.Error("projection changed the public URL identity")
	}
	if after := getTun(t, h, path, nil); after.Code != http.StatusOK || !bytes.Equal(legacy.Body.Bytes(), after.Body.Bytes()) {
		t.Fatal("opt-in changed a later default response")
	}
}

func panelFlatClientJSONProfiles(t *testing.T, body []byte, array bool) []json.RawMessage {
	t.Helper()
	if !array {
		return []json.RawMessage{body}
	}
	var profiles []json.RawMessage
	if json.Unmarshal(body, &profiles) != nil {
		t.Fatal("response did not preserve the array shape")
	}
	return profiles
}

func checkPanelFlatClientJSONOutbound(t *testing.T, previous, projected json.RawMessage, client panelFlatClient) {
	t.Helper()
	type profile struct {
		Outbounds []struct {
			Protocol string                     `json:"protocol"`
			Tag      string                     `json:"tag"`
			Settings map[string]json.RawMessage `json:"settings"`
			Stream   struct {
				Security string `json:"security"`
			} `json:"streamSettings"`
		} `json:"outbounds"`
	}
	var legacy, flat profile
	if json.Unmarshal(previous, &legacy) != nil || json.Unmarshal(projected, &flat) != nil || len(legacy.Outbounds) < 2 || len(flat.Outbounds) != len(legacy.Outbounds) {
		t.Fatal("response did not preserve the profile with its default outbounds")
	}
	first := flat.Outbounds[0]
	if first.Protocol != string(client.protocol) || first.Tag != "proxy" || first.Stream.Security != "tls" {
		t.Fatal("projection changed profile order, outbound identity or stream security")
	}
	wrapper, credentialKey := "vnext", "id"
	if client.protocol == model.Trojan || client.protocol == model.Shadowsocks {
		wrapper, credentialKey = "servers", "password"
	}
	if legacy.Outbounds[0].Settings[wrapper] == nil {
		t.Fatal("legacy control lacks the protocol wrapper")
	}
	var credential string
	var port int
	if first.Settings[wrapper] != nil || json.Unmarshal(first.Settings[credentialKey], &credential) != nil || credential != client.credential ||
		json.Unmarshal(first.Settings["port"], &port) != nil || port != client.port {
		t.Fatal("explicit flat selector did not project the protocol settings")
	}
	for i, entry := range flat.Outbounds[1:] {
		if entry.Tag != legacy.Outbounds[i+1].Tag || entry.Protocol != legacy.Outbounds[i+1].Protocol {
			t.Fatal("projection changed default outbound order")
		}
	}
}

func TestPanelFlatClientJSONRefusesInvalidProfile(t *testing.T) {
	for _, tc := range []struct{ name, mux string }{
		{"active-mux", `{"enabled":true}`},
		{"malformed-outbound", `{`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := flatClientJSONPanel(t, true, tc.mux)
			subID := uuid.NewString()
			addFlatClientJSONInbound(t, subID, model.VLESS, 24421)
			for _, endpoint := range []struct{ path, selector string }{
				{flatTestJSONPath + subID, "?xray=flat"},
				{flatTestSubPath + subID + "?format=json", "&xray=flat"},
			} {
				if legacy := getTun(t, h, endpoint.path, nil); legacy.Code != http.StatusOK {
					t.Fatalf("legacy control did not reach the response boundary (status %d)", legacy.Code)
				}
				w := getTun(t, h, endpoint.path+endpoint.selector, nil)
				if w.Code != http.StatusUnprocessableEntity || w.Body.String() != "incompatible client JSON" || w.Header().Get("Subscription-Userinfo") != "" {
					t.Errorf("incompatible profile did not return a fixed, redacted refusal (status %d)", w.Code)
				}
			}
		})
	}
}

func TestPanelFlatClientJSONNegotiatesOnlyOnJSON(t *testing.T) {
	h := flatClientJSONPanel(t, true, "")
	subID, unknown := uuid.NewString(), uuid.NewString()
	addFlatClientJSONInbound(t, subID, model.VLESS, 24422)
	for _, tc := range []struct{ name, prefix, query, sep string }{
		{"dedicated", flatTestJSONPath, "", "?"},
		{"list", flatTestSubPath, "?format=json", "&"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.prefix + subID + tc.query
			legacy := getTun(t, h, path, nil)
			if legacy.Code != http.StatusOK {
				t.Fatalf("legacy control has wrong status (%d)", legacy.Code)
			}
			for _, selector := range []string{"xray=flat&xray=legacy", "xray=legacy&xray=flat", "xray=flat&xray=flat", "xray=flat&xray=%ZZ"} {
				w := getTun(t, h, path+tc.sep+selector, nil)
				if w.Code != http.StatusBadRequest || w.Body.String() != "ambiguous xray selector" {
					t.Errorf("mixed or repeated flat selector was not rejected (status %d)", w.Code)
				}
			}
			alternate := getTun(t, h, path+tc.sep+"xray=Flat&xray=legacy", map[string]string{"User-Agent": "Xray"})
			if alternate.Code != http.StatusOK || !bytes.Equal(legacy.Body.Bytes(), alternate.Body.Bytes()) {
				t.Error("non-flat selectors or user agent changed the default response")
			}
			unknownPath := tc.prefix + unknown + tc.query
			before := getTun(t, h, unknownPath, nil)
			if after := getTun(t, h, unknownPath+tc.sep+"xray=flat", nil); before.Code != http.StatusBadRequest || after.Code != before.Code || after.Body.String() != before.Body.String() {
				t.Error("valid opt-in replaced the unknown-subscription refusal")
			}
		})
	}
	for _, tc := range []struct {
		name, query, sep, accept string
	}{
		{"encoded-links", "", "?", "text/plain"},
		{"apps", "?format=apps", "&", "application/json"},
		{"page", "", "?", "text/html"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := flatTestSubPath + subID + tc.query
			headers := map[string]string{"Accept": tc.accept}
			before := getTun(t, h, path, headers)
			after := getTun(t, h, path+tc.sep+"xray=flat&xray=legacy", headers)
			if before.Code != http.StatusOK || after.Code != before.Code || after.Header().Get("Content-Type") != before.Header().Get("Content-Type") || !bytes.Equal(before.Body.Bytes(), after.Body.Bytes()) {
				t.Fatal("non-client-JSON response changed when passed the selector")
			}
		})
	}
}

func TestPanelFlatClientJSONRequestIsolation(t *testing.T) {
	// Probe the real subscription handlers without the server's unrelated
	// legacy locale middleware, which mutates a global on parallel requests.
	if err := database.InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatal("could not initialize fixture database")
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	h := gin.New()
	NewSUBController(h.Group("/"), flatTestSubPath, flatTestJSONPath, "/clash/", true, false, false, false,
		"-ieo", "12", "", "", "", "", "", "", "", "", false, "", "")
	subID := uuid.NewString()
	addFlatClientJSONInbound(t, subID, model.VLESS, 24423)
	for _, tc := range []struct{ name, path, selector string }{
		{"dedicated", flatTestJSONPath + subID, "?xray=flat"},
		{"list", flatTestSubPath + subID + "?format=json", "&xray=flat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := []string{tc.path, tc.path + tc.selector}
			bodies := make([][]byte, len(paths))
			for i, path := range paths {
				w := getTun(t, h, path, nil)
				if w.Code != http.StatusOK {
					t.Fatalf("isolation control has wrong status (%d)", w.Code)
				}
				bodies[i] = w.Body.Bytes()
			}
			if bytes.Equal(bodies[0], bodies[1]) {
				t.Fatal("isolation controls did not reach different formats")
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range 12 {
				wg.Go(func() {
					<-start
					w := getTun(t, h, paths[i%2], nil)
					if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), bodies[i%2]) {
						t.Error("concurrent requests did not retain their own format")
					}
				})
			}
			close(start)
			wg.Wait()
		})
	}
}
