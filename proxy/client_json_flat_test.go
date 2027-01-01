package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/chain"

	"github.com/google/uuid"
)

const (
	hopFlatSubPath  = "/feed/clients/"
	hopFlatJSONPath = "/feed/configs/"
	hopFlatPublic   = "https://public.invalid"
)

func hopFlatClientJSON(t *testing.T, peer http.HandlerFunc) http.Handler {
	t.Helper()
	origin := httptest.NewServer(peer)
	t.Cleanup(origin.Close)
	host, port := hostPort(t, origin.URL)
	state := NewState()
	state.SetDocument(&chain.Document{
		Version: chain.DocumentVersion, Revision: 1, PublicSubURL: hopFlatPublic,
		NextHop: chain.NextHop{Host: host, SubPort: port, SubScheme: "http", SubPath: hopFlatSubPath, JsonPath: hopFlatJSONPath},
	})
	return testSubServer(t, &Config{}, state).Handler()
}

func requestHopFlatClientJSON(h http.Handler, path, accept string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "fixture-client")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

type hopFlatClientProfile struct {
	protocol, wrapper, credentialKey, credential string
	legacy                                       json.RawMessage
}

func legacyHopFlatClientProfile(t *testing.T, protocol, wrapper string) hopFlatClientProfile {
	t.Helper()
	fixture := hopFlatClientProfile{protocol: protocol, wrapper: wrapper, credential: uuid.NewString()}
	endpoint := map[string]any{"address": "origin.invalid", "port": 443}
	switch wrapper {
	case "vnext":
		fixture.credentialKey = "id"
		endpoint["users"] = []any{map[string]any{"id": fixture.credential}}
	case "servers":
		fixture.credentialKey = "password"
		endpoint["password"] = fixture.credential
	}
	var err error
	fixture.legacy, err = json.Marshal(map[string]any{
		"outbounds": []any{
			map[string]any{
				"protocol": protocol, "tag": "proxy", "settings": map[string]any{wrapper: []any{endpoint}},
				"streamSettings": map[string]string{"network": "tcp", "security": "tls"},
			},
			map[string]string{"protocol": "freedom", "tag": "direct"},
		},
	})
	if err != nil {
		t.Fatal("could not prepare legacy peer fixture")
	}
	return fixture
}

func TestHopFlatClientJSONFromLegacyPeer(t *testing.T) {
	profiles := []hopFlatClientProfile{
		legacyHopFlatClientProfile(t, "vless", "vnext"),
		legacyHopFlatClientProfile(t, "vmess", "vnext"),
		legacyHopFlatClientProfile(t, "trojan", "servers"),
		legacyHopFlatClientProfile(t, "shadowsocks", "servers"),
	}
	for _, tc := range []struct {
		name     string
		list     bool
		profiles []hopFlatClientProfile
	}{
		{"dedicated-object", false, profiles[:1]},
		{"dedicated-array", false, profiles},
		{"list-single", true, profiles[:1]},
		{"list-multiple", true, profiles},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subID := uuid.NewString()
			path, selector := hopFlatJSONPath+subID, "?xray=flat"
			if tc.list {
				path, selector = hopFlatSubPath+subID+"?format=json", "&xray=flat"
			}
			array := tc.list || len(tc.profiles) > 1
			legacy := []byte(tc.profiles[0].legacy)
			if array {
				var raws []json.RawMessage
				for _, p := range tc.profiles {
					raws = append(raws, p.legacy)
				}
				var err error
				legacy, err = json.Marshal(raws)
				if err != nil {
					t.Fatal("could not prepare response array")
				}
			}
			h := hopFlatClientJSON(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != path || r.Header.Get("Accept") != "text/plain" || r.UserAgent() == "fixture-client" {
					t.Error("hop did not use the historical upstream request")
				}
				w.Header().Set("Subscription-Userinfo", "upload=1; download=2; total=3; expire=0")
				w.Header().Set("Profile-Update-Interval", "12")
				w.Header().Set("Profile-Web-Page-Url", "https://internal.invalid")
				_, _ = w.Write(legacy)
			})
			before := requestHopFlatClientJSON(h, path, "application/json")
			if before.Code != http.StatusOK || !bytes.Equal(before.Body.Bytes(), legacy) {
				t.Fatal("hop's default response is not the legacy control")
			}
			w := requestHopFlatClientJSON(h, path+selector+"&client-option=extra", "application/json")
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json; charset=utf-8" {
				t.Fatalf("projection has wrong status or content type (status %d)", w.Code)
			}
			for _, key := range []string{"Subscription-Userinfo", "Profile-Update-Interval", "Profile-Web-Page-Url"} {
				if before.Header().Get(key) == "" || w.Header().Get(key) != before.Header().Get(key) {
					t.Errorf("projection changed the %s header", key)
				}
			}
			if w.Header().Get("Profile-Web-Page-Url") != hopFlatPublic+hopFlatSubPath+subID {
				t.Error("hop lost its public URL identity")
			}
			var got []json.RawMessage
			if array {
				if json.Unmarshal(w.Body.Bytes(), &got) != nil {
					t.Fatal("projection did not preserve the array shape")
				}
			} else {
				got = []json.RawMessage{w.Body.Bytes()}
			}
			if len(got) != len(tc.profiles) {
				t.Fatal("projection did not preserve the response shape")
			}
			for i, p := range tc.profiles {
				checkHopFlatClientProfile(t, got[i], p)
			}
			if after := requestHopFlatClientJSON(h, path, "application/json"); after.Code != http.StatusOK || !bytes.Equal(after.Body.Bytes(), legacy) {
				t.Fatal("hop's opt-in changed its later default response")
			}
			checkHopFlatClientJSONConcurrent(t, h, path, selector, legacy, w.Body.Bytes())
		})
	}
}

func checkHopFlatClientProfile(t *testing.T, raw json.RawMessage, want hopFlatClientProfile) {
	t.Helper()
	var got struct {
		Outbounds []struct {
			Protocol string                     `json:"protocol"`
			Tag      string                     `json:"tag"`
			Settings map[string]json.RawMessage `json:"settings"`
		} `json:"outbounds"`
	}
	if json.Unmarshal(raw, &got) != nil || len(got.Outbounds) != 2 || got.Outbounds[1].Tag != "direct" {
		t.Fatal("hop changed the profile envelope or default outbounds")
	}
	first := got.Outbounds[0]
	if first.Protocol != want.protocol || first.Tag != "proxy" {
		t.Fatal("hop changed profile order or outbound identity")
	}
	var credential string
	if first.Settings[want.wrapper] != nil || json.Unmarshal(first.Settings[want.credentialKey], &credential) != nil || credential != want.credential {
		t.Fatal("hop did not project the legacy peer's settings locally")
	}
}

func checkHopFlatClientJSONConcurrent(t *testing.T, h http.Handler, path, selector string, legacy, flat []byte) {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 8 {
		wg.Go(func() {
			<-start
			requestPath, want := path, legacy
			if i%2 == 1 {
				requestPath, want = path+selector, flat
			}
			w := requestHopFlatClientJSON(h, requestPath, "application/json")
			if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
				t.Error("concurrent requests did not retain their own format")
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestHopFlatClientJSONRefusesUnusablePeer(t *testing.T) {
	legacy := string(legacyHopFlatClientProfile(t, "vless", "vnext").legacy)
	activeMux := bytes.Replace([]byte(legacy), []byte(`"tag":"proxy"`), []byte(`"tag":"proxy","mux":{"enabled":true}`), 1)
	for _, tc := range []struct {
		name string
		body string
		list bool
	}{
		{"corrupt-json", legacy + "{", false},
		{"missing-outbounds", `{"routing":{}}`, false},
		{"null-outbounds", `{"outbounds":null}`, false},
		{"empty-outbounds", `{"outbounds":[]}`, false},
		{"ambiguous-outbounds", `{"outbounds":[{"protocol":"freedom"}],"OUTBOUNDS":[{"protocol":"blackhole"}]}`, false},
		{"active-mux", string(activeMux), false},
		{"empty-list", `[]`, true},
		{"object-on-list-endpoint", legacy, true},
		{"list-with-bad-profile", `[` + legacy + `,{}]`, true},
		{"older-peer-returned-links", uuid.NewString(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subID := uuid.NewString()
			path, selector := hopFlatJSONPath+subID, "?xray=flat"
			if tc.list {
				path, selector = hopFlatSubPath+subID+"?format=json", "&xray=flat"
			}
			h := hopFlatClientJSON(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Subscription-Userinfo", "upload=1; download=2; total=3; expire=0")
				_, _ = w.Write([]byte(tc.body))
			})
			before := requestHopFlatClientJSON(h, path, "application/json")
			if before.Code != http.StatusOK || before.Body.String() != tc.body {
				t.Fatal("old peer's response did not reach the projection boundary")
			}
			w := requestHopFlatClientJSON(h, path+selector, "application/json")
			if w.Code != http.StatusBadGateway || w.Body.String() != "subscription unavailable" || w.Header().Get("Subscription-Userinfo") != "" {
				t.Fatalf("unusable peer response did not produce a fixed refusal (status %d)", w.Code)
			}
		})
	}
}

func TestHopFlatClientJSONHonorsRefusals(t *testing.T) {
	subID := uuid.NewString()
	for _, tc := range []struct {
		name, path string
		status     int
	}{
		{"unknown-subscription", hopFlatSubPath + subID + "?format=json&xray=flat", http.StatusBadRequest},
		{"authentication", hopFlatJSONPath + subID + "?xray=flat", http.StatusForbidden},
		{"disabled-dedicated-path", hopFlatJSONPath + subID + "?xray=flat&xray=legacy", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const mediaType = "text/plain; charset=utf-8"
			refusal := uuid.NewString()
			h := hopFlatClientJSON(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("xray") {
					t.Error("hop forwarded the client selector to a refusing peer")
				}
				w.Header().Set("Content-Type", mediaType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(refusal))
			})
			w := requestHopFlatClientJSON(h, tc.path, "application/json")
			if w.Code != tc.status || w.Body.String() != refusal || w.Header().Get("Content-Type") != mediaType {
				t.Fatalf("opt-in replaced the peer's refusal (status %d)", w.Code)
			}
		})
	}
}

func TestHopFlatClientJSONNegotiatesOnlyOnJSON(t *testing.T) {
	subID := uuid.NewString()
	legacy := string(legacyHopFlatClientProfile(t, "vless", "vnext").legacy)
	links := "vless://" + uuid.NewString() + "@origin.invalid:443\n"
	h := hopFlatClientJSON(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("xray") {
			t.Error("unnegotiated selector leaked to the upstream request")
		}
		var body string
		switch {
		case r.URL.Path == hopFlatJSONPath+subID:
			body = legacy
		case r.URL.Query().Get("format") == "json":
			body = "[" + legacy + "]"
		case r.URL.Query().Get("format") == "apps" || r.URL.Path == fallbackTunPath+subID:
			body = `[]`
		default:
			body = links
		}
		_, _ = w.Write([]byte(body))
	})
	for _, tc := range []struct{ name, path, sep string }{
		{"dedicated", hopFlatJSONPath + subID, "?"},
		{"list", hopFlatSubPath + subID + "?format=json", "&"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := requestHopFlatClientJSON(h, tc.path, "application/json")
			for _, suffix := range []string{"xray=flat&xray=legacy", "xray=legacy&xray=flat", "xray=flat&xray=flat", "xray=flat&xray=%ZZ"} {
				w := requestHopFlatClientJSON(h, tc.path+tc.sep+suffix, "application/json")
				if w.Code != http.StatusBadRequest || w.Body.String() != "ambiguous xray selector" {
					t.Errorf("mixed or repeated flat selector was not rejected (status %d)", w.Code)
				}
			}
			after := requestHopFlatClientJSON(h, tc.path+tc.sep+"xray=Flat&xray=legacy", "application/json")
			if before.Code != http.StatusOK || after.Code != before.Code || !bytes.Equal(before.Body.Bytes(), after.Body.Bytes()) {
				t.Error("non-flat selectors changed the default response")
			}
		})
	}
	for _, tc := range []struct{ name, path, sep, accept string }{
		{"raw-links", hopFlatSubPath + subID, "?", "text/plain"},
		{"apps", hopFlatSubPath + subID + "?format=apps", "&", "application/json"},
		{"page", hopFlatSubPath + subID + "?format=json", "&", "text/html"},
		{"tunnels", fallbackTunPath + subID, "?", "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := requestHopFlatClientJSON(h, tc.path, tc.accept)
			after := requestHopFlatClientJSON(h, tc.path+tc.sep+"xray=flat&xray=legacy", tc.accept)
			if before.Code != http.StatusOK || after.Code != before.Code || after.Header().Get("Content-Type") != before.Header().Get("Content-Type") || !bytes.Equal(before.Body.Bytes(), after.Body.Bytes()) {
				t.Fatal("non-client-JSON response changed when passed the selector")
			}
		})
	}
}
