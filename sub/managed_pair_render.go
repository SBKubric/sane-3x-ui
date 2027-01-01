package sub

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coinman-dev/3ax-ui/v2/database/model"
)

const (
	// pairRenderMax bounds each rendered output.
	pairRenderMax = 16 << 10
	// pairSelector is a fixed local selector, never part of any output.
	pairSelector = "managed-pair-local-selector"
)

// pairUUIDv4 reports canonical lowercase RFC 4122 UUID version 4 syntax.
func pairUUIDv4(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
			continue
		case 14:
			if c != '4' {
				return false
			}
			continue
		case 19:
			if c != '8' && c != '9' && c != 'a' && c != 'b' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// renderManagedPair renders the closed VLESS TCP TLS shape for one approved
// public edge using the existing link and JSON serializers on disposable,
// independent inbound copies. Only in.Approval.EdgeHost, EdgePort and
// DisplayName select the destination and label; it performs no lookup, no I/O
// and no logging, and every failure is the fixed ErrManagedPair.
func renderManagedPair(in PairMaterial) (link, config string, err error) {
	defer func() {
		if recover() != nil {
			link, config, err = "", "", ErrManagedPair
		}
	}()
	link, config, ok := renderPair(in)
	if !ok {
		return "", "", ErrManagedPair
	}
	return link, config, nil
}

func renderPair(in PairMaterial) (string, string, bool) {
	ap := in.Approval
	if !pairDNS(ap.EdgeHost) || !pairDNS(in.ServerName) || ap.EdgePort < 1 || ap.EdgePort > 65535 {
		return "", "", false
	}
	if !pairUUIDv4(in.ClientID) {
		return "", "", false
	}
	if in.Fingerprint != "firefox" && in.Fingerprint != "chrome" {
		return "", "", false
	}
	name := ap.DisplayName
	if strings.TrimSpace(name) == "" || len(name) > 256 || !utf8.ValidString(name) {
		return "", "", false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return "", "", false
		}
	}

	var alpn []string
	if in.ALPN != nil {
		if len(in.ALPN) == 0 || len(in.ALPN) > 2 {
			return "", "", false
		}
		seen := map[string]bool{}
		for _, a := range in.ALPN {
			if (a != "h2" && a != "http/1.1") || seen[a] {
				return "", "", false
			}
			seen[a] = true
		}
		alpn = append([]string(nil), in.ALPN...)
	}

	settings, err := json.Marshal(map[string]any{
		"clients":    []model.Client{{ID: in.ClientID, Email: pairSelector, Enable: true}},
		"decryption": "none",
	})
	if err != nil {
		return "", "", false
	}
	var alpnValue any
	if alpn != nil {
		alpnValue = alpn
	}
	stream, err := json.Marshal(map[string]any{
		"network":     "tcp",
		"security":    "tls",
		"tcpSettings": map[string]any{},
		"tlsSettings": map[string]any{
			"serverName": in.ServerName,
			"alpn":       alpnValue,
			"settings":   map[string]any{"fingerprint": in.Fingerprint},
		},
	})
	if err != nil {
		return "", "", false
	}
	newInbound := func() *model.Inbound {
		return &model.Inbound{
			Enable:         true,
			Listen:         "",
			Port:           ap.EdgePort,
			Protocol:       model.VLESS,
			Remark:         name,
			Settings:       string(settings),
			StreamSettings: string(stream),
		}
	}

	svc := NewSubService(false, "-i", "")
	svc.address = ap.EdgeHost
	svc.overrideHost = ap.EdgeHost
	svc.overrideOn = true
	js := NewSubJsonService("", "", "", "", svc)

	link := svc.getLink(newInbound(), pairSelector)
	raws := js.getConfig(newInbound(), model.Client{ID: in.ClientID, Email: pairSelector, Enable: true}, ap.EdgeHost)
	if len(raws) != 1 {
		return "", "", false
	}
	text, err := json.MarshalIndent(raws[0], "", "  ")
	if err != nil {
		return "", "", false
	}
	config := string(text)

	if link == "" || config == "" || len(link) > pairRenderMax || len(config) > pairRenderMax {
		return "", "", false
	}
	if !pairCheckLink(link, in, alpn) || !pairCheckConfig(config, in, alpn) {
		return "", "", false
	}
	return link, config, true
}

func pairCheckLink(link string, in PairMaterial, alpn []string) bool {
	ap := in.Approval
	if strings.ContainsAny(link, "\r\n") {
		return false
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "vless" || u.User == nil {
		return false
	}
	if _, hasPw := u.User.Password(); hasPw || u.User.Username() != in.ClientID {
		return false
	}
	if u.Hostname() != ap.EdgeHost || u.Port() != strconv.Itoa(ap.EdgePort) {
		return false
	}
	if u.Path != "" || u.Fragment != ap.DisplayName {
		return false
	}
	q := u.Query()
	want := map[string]string{"type": "tcp", "security": "tls", "sni": in.ServerName, "fp": in.Fingerprint}
	if alpn != nil {
		want["alpn"] = strings.Join(alpn, ",")
	}
	if len(q) != len(want) {
		return false
	}
	for k, v := range want {
		vs, ok := q[k]
		if !ok || len(vs) != 1 || vs[0] != v {
			return false
		}
	}
	return true
}

func pairCheckConfig(config string, in PairMaterial, alpn []string) bool {
	ap := in.Approval
	var doc struct {
		Remarks   string `json:"remarks"`
		Outbounds []struct {
			Protocol string `json:"protocol"`
			Tag      string `json:"tag"`
			Settings struct {
				Vnext []struct {
					Address string `json:"address"`
					Port    int    `json:"port"`
					Users   []struct {
						ID         string `json:"id"`
						Encryption string `json:"encryption"`
						Flow       string `json:"flow"`
					} `json:"users"`
				} `json:"vnext"`
			} `json:"settings"`
			StreamSettings struct {
				Network     string `json:"network"`
				Security    string `json:"security"`
				TLSSettings struct {
					ServerName  string   `json:"serverName"`
					Fingerprint string   `json:"fingerprint"`
					ALPN        []string `json:"alpn"`
				} `json:"tlsSettings"`
			} `json:"streamSettings"`
		} `json:"outbounds"`
	}
	if json.Unmarshal([]byte(config), &doc) != nil || doc.Remarks != ap.DisplayName {
		return false
	}
	var proxy *int
	for i := range doc.Outbounds {
		if doc.Outbounds[i].Tag == "proxy" {
			if proxy != nil {
				return false
			}
			idx := i
			proxy = &idx
		}
	}
	if proxy == nil {
		return false
	}
	o := doc.Outbounds[*proxy]
	if o.Protocol != "vless" || len(o.Settings.Vnext) != 1 {
		return false
	}
	v := o.Settings.Vnext[0]
	if v.Address != ap.EdgeHost || v.Port != ap.EdgePort || len(v.Users) != 1 {
		return false
	}
	if v.Users[0].ID != in.ClientID || v.Users[0].Encryption != "none" || v.Users[0].Flow != "" {
		return false
	}
	s := o.StreamSettings
	if s.Network != "tcp" || s.Security != "tls" ||
		s.TLSSettings.ServerName != in.ServerName || s.TLSSettings.Fingerprint != in.Fingerprint {
		return false
	}
	if len(s.TLSSettings.ALPN) != len(alpn) {
		return false
	}
	for i := range alpn {
		if s.TLSSettings.ALPN[i] != alpn[i] {
			return false
		}
	}
	return true
}
