package sub

import (
	"encoding/json"
	"net/http"

	"github.com/coinman-dev/3ax-ui/v2/xray"

	"github.com/gin-gonic/gin"
)

func (a *SUBController) initClientJSONRoutes(g *gin.RouterGroup) {
	g.Group(a.subPath).GET(":subid", withFlatClientJSON(a.subs, a.flatClientJSONList, true))
	if a.jsonEnabled {
		g.Group(a.subJsonPath).GET(":subid", withFlatClientJSON(a.subJsons, a.flatClientJSONDedicated, false))
	}
}

func withFlatClientJSON(legacy, selected gin.HandlerFunc, list bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Only the client config list negotiates on the links path.
		if list && c.Query("format") != "json" {
			legacy(c)
			return
		}
		flat, ok := flatClientJSONRequested(c)
		if !ok {
			return
		}
		if !flat {
			legacy(c)
			return
		}
		selected(c)
	}
}

func (a *SUBController) flatClientJSONList(c *gin.Context) {
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	configs, header, err := a.subJsonService.GetConfigs(c.Param("subid"), host)
	if err != nil || len(configs) == 0 {
		c.String(http.StatusBadRequest, "Error!")
		return
	}
	list := make([]json.RawMessage, 0, len(configs))
	for _, config := range configs {
		list = append(list, json.RawMessage(config))
	}
	body, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		writeIncompatibleClientJSON(c)
		return
	}
	body, ok := projectFlatClientJSON(c, body, true)
	if !ok {
		return
	}
	profileURL := a.profileURL(c, scheme, hostWithPort)
	a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileURL, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

func (a *SUBController) flatClientJSONDedicated(c *gin.Context) {
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	jsonSub, header, err := a.subJsonService.GetJson(c.Param("subid"), host)
	// An unknown subscription has neither a body nor a header. An empty
	// serialization with a traffic header still needs a compatibility refusal.
	if err != nil || (len(jsonSub) == 0 && header == "") {
		c.String(http.StatusBadRequest, "Error!")
		return
	}
	body, ok := projectFlatClientJSON(c, []byte(jsonSub), false)
	if !ok {
		return
	}
	profileURL := a.profileURL(c, scheme, hostWithPort)
	a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileURL, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)
	c.String(http.StatusOK, string(body))
}

func flatClientJSONRequested(c *gin.Context) (flat, ok bool) {
	flat, err := xray.FlatClientJSONRequested(c.Request.URL.RawQuery)
	if err != nil {
		c.String(http.StatusBadRequest, "ambiguous xray selector")
		return false, false
	}
	return flat, true
}

func projectFlatClientJSON(c *gin.Context, body []byte, listOnly bool) ([]byte, bool) {
	projected, err := xray.FlatClientJSON(body, listOnly)
	if err != nil {
		writeIncompatibleClientJSON(c)
		return nil, false
	}
	return projected, true
}

func writeIncompatibleClientJSON(c *gin.Context) {
	c.String(http.StatusUnprocessableEntity, "incompatible client JSON")
}
