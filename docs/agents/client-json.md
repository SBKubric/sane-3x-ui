# Opt-in flat client JSON

On the panel or a compatible hop, add `xray=flat` to an existing client JSON request. Use the configured prefixes if they differ from `/json/` and `/sub/`.

| Request | Successful body |
| --- | --- |
| `/json/<subid>?xray=flat` | One JSON object for one profile, or an array for several. This path must already be enabled. |
| `/sub/<subid>?format=json&xray=flat` | An array even for one profile. Available with the dedicated JSON path disabled. |

Only an explicit `xray=flat` selects the new layout. Other selectors, the default JSON, link feeds, HTML and its copy buttons, the app list, and tunnel downloads are unchanged. The hop projects the reply locally; it does not forward the selector or change the public subscription identity.

The conversion removes supported one-endpoint legacy `settings.vnext`/`settings.servers` (and nested `users`) wrappers, preserving profile and outbound order and their other settings. It is not a general Xray config check. Active legacy mux on affected outbounds and ambiguous or unsupported layouts are refused, not dropped. A duplicated `xray` selector including `flat` returns HTTP 400 on a JSON response; an incompatible generated profile returns 422, and an unusable successful upstream body returns 502. Existing upstream 4xx refusals are passed through as before. There is no partial result or automatic fallback to legacy JSON.
