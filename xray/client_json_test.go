package xray

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestFlatClientJSONPreservesUnchangedFields(t *testing.T) {
	const outbound = `{"tag":"proxy","protocol":"vless","streamSettings":{"security":"tls","extension":9007199254740993},"mux":{"enabled":false},"settings":{"vnext":[{"address":"example.invalid","port":443,"users":[{"id":"fixture-id","encryption":"none","extension":9007199254740995}]}]}}`
	const direct = `{"protocol":"freedom","tag":"direct","settings":{"size":9007199254740997}}`
	const profile = `{"routing":{"extension":"<untouched>","size":9007199254740999},"outbounds":[` + outbound + `,` + direct + `],"remarks":"fixture"}`
	for _, tc := range []struct {
		name, body string
		list       bool
	}{
		{"object", profile, false},
		{"list", `[` + profile + `]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte(tc.body)
			out, err := FlatClientJSON(input, tc.list)
			if err != nil {
				t.Fatal("could not project the profile")
			}
			var got, want json.RawMessage = out, []byte(profile)
			if tc.list {
				var profiles []json.RawMessage
				if json.Unmarshal(out, &profiles) != nil || len(profiles) != 1 {
					t.Fatal("projection did not preserve the list envelope")
				}
				got = profiles[0]
			}
			checkFlatClientJSONFields(t, got, want)
			again, err := FlatClientJSON(out, tc.list)
			if err != nil || !bytes.Equal(again, out) {
				t.Fatal("an already flat response changed on repeated projection")
			}
			out[0] = ' '
			if string(input) != tc.body {
				t.Fatal("output aliases or mutates the input buffer")
			}
		})
	}
}

func checkFlatClientJSONFields(t *testing.T, got, want json.RawMessage) {
	t.Helper()
	var a, b map[string]json.RawMessage
	if json.Unmarshal(got, &a) != nil || json.Unmarshal(want, &b) != nil || len(a) != len(b) {
		t.Fatal("profile fields were lost or added")
	}
	if !equalRawClientJSON(a["routing"], b["routing"]) || !equalRawClientJSON(a["remarks"], b["remarks"]) {
		t.Fatal("projection rewrote non-target profile values")
	}
	var outbounds, previous []json.RawMessage
	if json.Unmarshal(a["outbounds"], &outbounds) != nil || json.Unmarshal(b["outbounds"], &previous) != nil || len(outbounds) != 2 || !equalRawClientJSON(outbounds[1], previous[1]) {
		t.Fatal("projection changed or reordered default outbounds")
	}
	a, b = nil, nil
	if json.Unmarshal(outbounds[0], &a) != nil || json.Unmarshal(previous[0], &b) != nil || len(a) != len(b) {
		t.Fatal("projection did not keep the target outbound")
	}
	for _, field := range []string{"tag", "protocol", "streamSettings", "mux"} {
		if !equalRawClientJSON(a[field], b[field]) {
			t.Errorf("projection changed the %s field", field)
		}
	}
	if !equalRawClientJSON(a["settings"], []byte(`{"address":"example.invalid","encryption":"none","extension":9007199254740995,"id":"fixture-id","port":443}`)) {
		t.Fatal("flattened settings did not preserve the endpoint and user fields")
	}
}

func equalRawClientJSON(a, b []byte) bool {
	var ca, cb bytes.Buffer
	return json.Compact(&ca, a) == nil && json.Compact(&cb, b) == nil && bytes.Equal(ca.Bytes(), cb.Bytes())
}

func TestFlatClientJSONRejectsInvalidEnvelope(t *testing.T) {
	const valid = `{"outbounds":[{"protocol":"freedom"}]}`
	for _, tc := range []struct {
		name, body string
		list       bool
	}{
		{"empty", ` `, false},
		{"trailing-value", valid + `null`, false},
		{"invalid-utf8", `{"outbounds":[{"protocol":"freedom"}],"remarks":"` + "\xff" + `"}`, false},
		{"bare-outbound", `{"protocol":"freedom"}`, false},
		{"object-outbounds", `{"outbounds":{"protocol":"freedom"}}`, false},
		{"null-outbound", `{"outbounds":[null]}`, false},
		{"bare-outbound-entry", `{"outbounds":[{}]}`, false},
		{"wrong-settings-type", `{"outbounds":[{"protocol":"vless","settings":null}]}`, false},
		{"duplicate-outbounds", `{"outbounds":[{"protocol":"freedom"}],"\u004futbounds":[{"protocol":"freedom"}]}`, false},
		{"dedicated-singleton-array", `[` + valid + `]`, false},
		{"list-object", valid, true},
		{"list-null", `null`, true},
		{"list-partial", `[` + valid + `,{}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := FlatClientJSON([]byte(tc.body), tc.list)
			if out != nil || err == nil || err.Error() != "incompatible client JSON" {
				t.Fatal("invalid envelope did not yield an empty result and redacted error")
			}
		})
	}
}

func TestFlatClientJSONRejectsIncompatibleOutboundSettings(t *testing.T) {
	for _, tc := range []struct{ name, outbound string }{
		{"active-legacy-mux", `{"protocol":"vmess","settings":{"vnext":[{"address":"example.invalid","users":[{"id":"fixture-id"}]}]},"mux":{"enabled":true}}`},
		{"multiple-legacy-endpoints", `{"protocol":"trojan","settings":{"servers":[{"address":"a.invalid"},{"address":"b.invalid"}]}}`},
		{"unsupported-legacy-uot", `{"protocol":"shadowsocks","settings":{"servers":[{"address":"example.invalid","method":"2022-blake3-aes-128-gcm","uot":true}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := FlatClientJSON([]byte(`{"outbounds":[`+tc.outbound+`]}`), false)
			if out != nil || err == nil || err.Error() != "incompatible client JSON" {
				t.Fatal("incompatible settings did not yield an empty result and redacted error")
			}
		})
	}
}
