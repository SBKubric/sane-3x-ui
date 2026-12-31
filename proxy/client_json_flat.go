package proxy

import (
	"net/http"

	"github.com/coinman-dev/3ax-ui/v2/xray"

	"github.com/gin-gonic/gin"
)

// projectUpstreamClientJSON negotiates only after a successful response. The
// peer controls whether its JSON path exists, even if the client asks for flat.
func projectUpstreamClientJSON(c *gin.Context, body []byte, listOnly bool) ([]byte, bool) {
	flat, err := xray.FlatClientJSONRequested(c.Request.URL.RawQuery)
	if err != nil {
		c.String(http.StatusBadRequest, "ambiguous xray selector")
		return nil, false
	}
	if flat {
		body, err = xray.FlatClientJSON(body, listOnly)
	}
	if err != nil || len(body) == 0 {
		c.String(http.StatusBadGateway, "subscription unavailable")
		return nil, false
	}
	return body, true
}
