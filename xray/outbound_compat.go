package xray

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/xtls/xray-core/common/geodata"
	xraynet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/infra/conf"
)

// FlatOutboundSettings projects legacy single-endpoint outbounds into the flat
// settings accepted by the current Xray core. It does not validate unrelated
// settings or change the supplied JSON. An incompatible list yields no output.
func FlatOutboundSettings(outbounds []byte) ([]byte, error) {
	if len(outbounds) == 0 {
		return bytes.Clone(outbounds), nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(outbounds, &entries); err != nil {
		return nil, errors.New("outbounds must be a JSON array")
	}
	changed := false
	for i, entry := range entries {
		flat, err := flattenLegacyOutbound(entry)
		if err != nil {
			return nil, fmt.Errorf("outbounds[%d]: %w", i, err)
		}
		if flat != nil {
			entries[i] = flat
			changed = true
		}
	}
	if !changed {
		return bytes.Clone(outbounds), nil
	}
	// Keep untouched entries verbatim, in their original order.
	out := append(make([]byte, 0, len(outbounds)), '[')
	for i, entry := range entries {
		if i != 0 {
			out = append(out, ',')
		}
		out = append(out, entry...)
	}
	return append(out, ']'), nil
}

// RuntimeOutboundSettings projects old settings and checks runtime-only
// transport and mux compatibility before side effects. The format-only
// FlatOutboundSettings does not enforce these runtime policies.
func RuntimeOutboundSettings(outbounds []byte) ([]byte, error) {
	flat, err := FlatOutboundSettings(outbounds)
	if err != nil || len(flat) == 0 {
		return flat, err
	}
	var entries []json.RawMessage
	if json.Unmarshal(flat, &entries) != nil {
		return nil, errors.New("could not read projected runtime outbounds")
	}
	for i, entry := range entries {
		if err := checkOutboundRuntime(entry); err != nil {
			return nil, fmt.Errorf("outbounds[%d]: %w", i, err)
		}
	}
	return flat, nil
}

func checkOutboundRuntime(raw json.RawMessage) error {
	var outbound struct {
		Protocol string          `json:"protocol"`
		Settings json.RawMessage `json:"settings"`
		Stream   *struct {
			Security string `json:"security"`
		} `json:"streamSettings"`
	}
	decodeErr := json.Unmarshal(raw, &outbound)
	protocol := strings.ToLower(outbound.Protocol)
	switch protocol {
	case "vmess", "vless", "trojan", "shadowsocks", "socks", "http":
		if legacyOutboundMuxEnabled(raw) {
			return errors.New("legacy mux.enabled is ignored by the target Xray core; roll back the upgrade or reconfigure the outbound")
		}
	}
	if protocol != "vless" && protocol != "trojan" {
		return nil
	}
	if decodeErr != nil {
		return fmt.Errorf("%s outbound has invalid streamSettings; check the transport security configuration", protocol)
	}
	if outbound.Stream != nil {
		switch strings.ToLower(outbound.Stream.Security) {
		case "tls", "reality":
			// These modes do not downgrade to plaintext. Leave their full
			// validation (e.g. opening certificate files) to the core.
			return nil
		case "", "none":
		default:
			return fmt.Errorf("%s outbound has unsupported streamSettings.security; select a security mode supported by Xray", protocol)
		}
	}

	var target struct {
		Address json.RawMessage `json:"address"`
	}
	if outbound.Settings != nil && json.Unmarshal(outbound.Settings, &target) != nil {
		return fmt.Errorf("%s outbound has invalid settings for transport preflight", protocol)
	}
	var address string
	if target.Address != nil && json.Unmarshal(target.Address, &address) != nil {
		return fmt.Errorf("%s outbound address must be a string for transport preflight", protocol)
	}
	fromEnv := strings.HasPrefix(address, "env:")
	if !fromEnv && isPrivateTransportEndpoint(xraynet.ParseAddress(address)) {
		return nil
	}

	protection := "TLS or REALITY"
	if protocol == "vless" {
		protection += " or valid VLESS encryption"
		// The core tests the encryption exception after parsing the account.
		// Validate only the supplied ID and encryption in an inert sub-config;
		// never build user-supplied transport, file or reverse settings here.
		var account struct {
			ID         string `json:"id"`
			Encryption string `json:"encryption"`
		}
		if outbound.Settings != nil && json.Unmarshal(outbound.Settings, &account) != nil {
			return errors.New("could not verify VLESS outbound encryption; check settings.id and settings.encryption")
		}
		if account.Encryption != "" && account.Encryption != "none" {
			probe := conf.VLessOutboundConfig{Id: account.ID, Encryption: account.Encryption}
			if _, err := probe.Build(); err != nil {
				return errors.New("could not verify VLESS outbound encryption; check settings.id and settings.encryption")
			}
			return nil
		}
	}
	if fromEnv {
		return fmt.Errorf("cannot verify whether the %s outbound address from the environment is private; configure %s or roll back the upgrade", protocol, protection)
	}
	return fmt.Errorf("%s outbound to a non-private endpoint requires %s; configure protection or roll back the upgrade", protocol, protection)
}

func isPrivateTransportEndpoint(address xraynet.Address) bool {
	if address.Family().IsIP() {
		// The pinned transport policy intentionally does not use the wider
		// GeoIP private matcher (which includes, e.g., documentation ranges).
		ip := address.IP()
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	domain := strings.TrimSuffix(strings.ToLower(address.Domain()), ".")
	return geodata.GetPrivateDomainMatcher().MatchAny(domain)
}

func legacyOutboundMuxEnabled(raw json.RawMessage) bool {
	var outbound struct {
		Mux *struct {
			Enabled bool `json:"enabled"`
		} `json:"mux"`
	}
	// Use the old pointer-to-struct semantics for the enabled flag, without
	// validating unrelated fields or treating settings.multiplex as legacy mux.
	_ = json.Unmarshal(raw, &outbound)
	return outbound.Mux != nil && outbound.Mux.Enabled
}

// Collect every case-folded settings field before deciding whether the
// outbound is legacy. A single RawMessage would keep only the last occurrence.
type outboundSettingsFields []json.RawMessage

func (fields *outboundSettingsFields) UnmarshalJSON(raw []byte) error {
	*fields = append(*fields, bytes.Clone(raw))
	return nil
}

func flattenLegacyOutbound(raw json.RawMessage) ([]byte, error) {
	var head struct {
		Protocol string                 `json:"protocol"`
		Settings outboundSettingsFields `json:"settings"`
	}
	if json.Unmarshal(raw, &head) != nil || len(head.Settings) == 0 {
		return nil, nil
	}

	protocol := strings.ToLower(head.Protocol)
	container := "servers"
	var details, settingsOnly []string
	switch protocol {
	case "vmess":
		container = "vnext"
		details = []string{"id", "security", "experiments"}
		settingsOnly = []string{"multiplex"}
	case "vless":
		container = "vnext"
		details = []string{"id", "flow", "seed", "encryption", "testpre", "testseed"}
		settingsOnly = []string{"multiplex", "reverse"}
	case "trojan":
		details = []string{"password", "flow"}
	case "shadowsocks":
		details = []string{"method", "password", "uot", "uotversion"}
	case "socks", "http":
		details = []string{"user", "pass"}
		if protocol == "http" {
			settingsOnly = []string{"headers"}
		}
	default:
		return nil, nil
	}

	var legacy json.RawMessage
	for _, settings := range head.Settings {
		legacy = legacyOutboundContainer(settings, container)
		if legacy != nil && len(head.Settings) > 1 {
			return nil, errors.New("duplicate settings fields include legacy settings; keep only one settings object")
		}
	}
	selected := head.Settings[len(head.Settings)-1]
	if legacy == nil {
		if protocol == "shadowsocks" {
			return nil, rejectShadowsocksUoT(selected)
		}
		return nil, nil
	}

	outbound, err := decodeOutboundCompatObject(raw)
	if err != nil {
		return nil, fmt.Errorf("outbound: %w", err)
	}
	settings, err := decodeOutboundCompatObject(selected)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	delete(settings, container)
	if settings.hasAny("address", "port", "level", "email", "users", "vnext", "servers") || settings.hasAny(details...) {
		return nil, errors.New("settings mix legacy and flat outbound fields")
	}
	if container == "vnext" {
		if err := checkLegacyVnextOptions(protocol, settings); err != nil {
			return nil, err
		}
	}
	var endpoints []json.RawMessage
	if json.Unmarshal(legacy, &endpoints) != nil || len(endpoints) != 1 {
		return nil, fmt.Errorf("settings.%s must contain exactly one endpoint", container)
	}
	endpoint, err := decodeOutboundCompatObject(endpoints[0])
	if err != nil {
		return nil, fmt.Errorf("legacy endpoint: %w", err)
	}
	if outboundCompatString(endpoint["address"].value) == "" {
		return nil, errors.New("legacy endpoint must have an address")
	}
	if endpoint.hasAny("vnext", "servers") || endpoint.hasAny(settingsOnly...) {
		return nil, errors.New("legacy endpoint mixes endpoint and settings fields")
	}
	if protocol == "shadowsocks" {
		if err := rejectShadowsocksUoT(endpoints[0]); err != nil {
			return nil, err
		}
	}

	requiredUser := container == "vnext"
	optionalUser := protocol == "socks" || protocol == "http"
	if requiredUser || optionalUser {
		if endpoint.hasAny("level", "email") || endpoint.hasAny(details...) {
			return nil, errors.New("legacy endpoint mixes endpoint and user fields")
		}
		users := endpoint["users"].value
		delete(endpoint, "users")
		user, err := legacyOutboundUser(users, requiredUser, settingsOnly)
		if err != nil {
			return nil, err
		}
		if err := settings.merge(user); err != nil {
			return nil, err
		}
	} else if endpoint.hasAny("users") {
		return nil, errors.New("unexpected users in legacy endpoint")
	}
	if err := settings.merge(endpoint); err != nil {
		return nil, err
	}
	flatSettings, err := settings.encode()
	if err != nil {
		return nil, err
	}
	outbound["settings"] = outboundCompatField{outbound["settings"].name, flatSettings}
	return outbound.encode()
}

func legacyOutboundContainer(raw json.RawMessage, name string) json.RawMessage {
	var probe struct {
		Vnext   json.RawMessage `json:"vnext"`
		Servers json.RawMessage `json:"servers"`
	}
	_ = json.Unmarshal(raw, &probe)
	if name == "vnext" {
		return probe.Vnext
	}
	return probe.Servers
}

func checkLegacyVnextOptions(protocol string, settings outboundCompatObject) error {
	if reverse := settings["reverse"].value; protocol == "vless" && reverse != nil && !bytes.Equal(reverse, []byte("null")) {
		return errors.New("legacy settings.vnext cannot be mixed with settings.reverse; remove the sibling or explicitly configure a flat VLESS outbound")
	}
	raw := settings["multiplex"].value
	if raw == nil {
		return nil
	}
	// Only build the pinned multiplex sub-config: it returns nil for inert
	// settings, and neither reads files nor builds the outbound or stream.
	var mux *conf.MultiplexConfig
	if json.Unmarshal(raw, &mux) == nil {
		built, err := mux.Build()
		if err == nil {
			if built == nil {
				return nil
			}
			return errors.New("active settings.multiplex beside legacy settings.vnext would change behavior; remove the sibling or explicitly configure a flat outbound")
		}
	}
	return errors.New("invalid settings.multiplex beside legacy settings.vnext; remove the sibling or explicitly configure valid flat settings")
}

func legacyOutboundUser(raw json.RawMessage, required bool, settingsOnly []string) (outboundCompatObject, error) {
	var users []json.RawMessage
	if raw != nil && json.Unmarshal(raw, &users) != nil {
		return nil, errors.New("legacy users must be an array")
	}
	if required && len(users) != 1 {
		return nil, errors.New("legacy endpoint must have exactly one user")
	}
	if len(users) > 1 {
		return nil, errors.New("legacy endpoint must have at most one user")
	}
	if len(users) == 0 {
		return nil, nil
	}
	user, err := decodeOutboundCompatObject(users[0])
	if err != nil {
		return nil, fmt.Errorf("legacy user: %w", err)
	}
	if user.hasAny("address", "port", "users", "vnext", "servers") || user.hasAny(settingsOnly...) {
		return nil, errors.New("legacy user mixes user and endpoint or settings fields")
	}
	// The old SOCKS/HTTP reader built an account for any users[0]. The flat
	// reader only builds an account for a nonempty username. Do not lose auth.
	if !required && outboundCompatString(user["user"].value) == "" {
		return nil, errors.New("legacy SOCKS/HTTP user needs a nonempty username to preserve authentication")
	}
	return user, nil
}

func rejectShadowsocksUoT(raw json.RawMessage) error {
	var old struct {
		Method string `json:"method"`
		UoT    bool   `json:"uot"`
	}
	_ = json.Unmarshal(raw, &old)
	// Only the legacy AEAD-2022 branch applied UoT. Do not infer support
	// from the presence of the option in JSON: the pinned reader ignores it.
	if old.UoT && strings.HasPrefix(old.Method, "2022-") {
		return errors.New("Shadowsocks 2022 UoT is not supported by the target Xray core; roll back the upgrade or update the outbound")
	}
	return nil
}

func outboundCompatString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// Keep the original spelling and raw values; index fields with the same case
// folding used by encoding/json's struct matching for collision checks.
type outboundCompatField struct {
	name  string
	value json.RawMessage
}

type outboundCompatObject map[string]outboundCompatField

func decodeOutboundCompatObject(raw json.RawMessage) (outboundCompatObject, error) {
	if len(raw) == 0 || raw[0] != '{' {
		return nil, errors.New("must be a JSON object")
	}
	// raw was already syntax-checked by the JSON array decoder.
	d := json.NewDecoder(bytes.NewReader(raw))
	_, _ = d.Token()
	fields := make(outboundCompatObject)
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil, errors.New("invalid JSON object")
		}
		key := strings.Map(func(r rune) rune {
			for {
				next := unicode.SimpleFold(r)
				if next <= r {
					if 'A' <= next && next <= 'Z' {
						return next + ('a' - 'A')
					}
					return next
				}
				r = next
			}
		}, name)
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate fields in JSON object")
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, errors.New("invalid JSON object")
		}
		fields[key] = outboundCompatField{name, value}
	}
	return fields, nil
}

func (o outboundCompatObject) hasAny(keys ...string) bool {
	for _, key := range keys {
		if _, ok := o[key]; ok {
			return true
		}
	}
	return false
}

func (o outboundCompatObject) merge(fields outboundCompatObject) error {
	for key, field := range fields {
		if _, exists := o[key]; exists {
			return errors.New("legacy outbound fields collide")
		}
		o[key] = field
	}
	return nil
}

func (o outboundCompatObject) encode() ([]byte, error) {
	fields := make(map[string]json.RawMessage, len(o))
	for _, field := range o {
		fields[field.name] = field.value
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, errors.New("could not encode outbound projection")
	}
	return b, nil
}
