package sub

import "encoding/json"

// An imported extra replaces the optional settings, including padding. Only
// path, host and mode still come from the outer object. JSON null, like {},
// leaves no optional settings; only an absent extra uses the outer fields.
func xhttpLinkSettings(xhttp map[string]any) (path, host, mode string, options map[string]any) {
	path, _ = xhttp["path"].(string)
	host, _ = xhttp["host"].(string)
	mode, _ = xhttp["mode"].(string)
	if nested, exists := xhttp["extra"]; exists {
		options, _ = nested.(map[string]any)
		return path, host, mode, options
	}
	if host == "" {
		headers, _ := xhttp["headers"].(map[string]any)
		host = searchHost(headers)
	}
	return path, host, mode, xhttp
}

// xhttpClientExtra is the allowlist shared by the URL and VMess feed encoders.
// Path, host, mode and the legacy padding fields have their own wire formats.
func xhttpClientExtra(xhttp map[string]any) map[string]any {
	extra := make(map[string]any)
	for _, key := range []string{
		"uplinkHTTPMethod", "uplinkDataPlacement", "uplinkDataKey",
		"sessionPlacement", "sessionIDPlacement", "sessionKey", "sessionIDKey", "seqPlacement", "seqKey",
	} {
		if v, ok := xhttp[key].(string); ok && v != "" {
			extra[key] = v
		}
	}
	for _, key := range []string{"uplinkChunkSize", "scMaxEachPostBytes", "scMinPostsIntervalMs"} {
		// Zero selects the fallback for these ranges. The inbound form
		// also saves 1000000 as its stock maximum POST size.
		v := xhttp[key]
		switch n := v.(type) {
		case string:
			if n == "" || n == "0" || (key == "scMaxEachPostBytes" && n == "1000000") {
				continue
			}
		case float64:
			if n == 0 || (key == "scMaxEachPostBytes" && n == 1000000) {
				continue
			}
		case json.Number:
			if value, ok := xhttpExactInt(string(n), 64); ok && (value == 0 || (key == "scMaxEachPostBytes" && value == 1000000)) {
				continue
			}
		default:
			continue
		}
		extra[key] = v
	}
	if xhttp["noGRPCHeader"] == true {
		extra["noGRPCHeader"] = true
	}
	for _, key := range []string{"headers", "xmux"} {
		if v, ok := xhttp[key].(map[string]any); ok && len(v) > 0 {
			extra[key] = v
		}
	}
	return extra
}
