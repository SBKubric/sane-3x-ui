// Run only as a Go overlay over the root module's sub package; see ../README.md.
package sub

import (
	"encoding/base64"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/coinman-dev/3ax-ui/v2/database"
	"github.com/coinman-dev/3ax-ui/v2/database/model"
	"github.com/coinman-dev/3ax-ui/v2/xray"
)

func TestIteration10LegacyListOracle(t *testing.T) {
	t.Chdir("..") // The legacy middleware locates its translations from the panel root.
	golden, err := os.ReadFile("fleet/internal/feed/delivery/testdata/legacy-list.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, encrypt := range []string{"false", "true"} {
		t.Run(encrypt, func(t *testing.T) {
			engine := newTunTestServer(t, map[string]string{
				"subEncrypt": encrypt, "subShowInfo": "false", "remarkModel": "-io",
			})
			storeVlessClient(t, 1, "e08-a", "e08-demo")
			storeXhttpClient(t, 2, "e08-b", "e08-demo")
			db := database.GetDB()
			if err := db.Model(&model.Inbound{}).Where("id = ?", 1).Updates(map[string]any{
				"listen": "edge-a.example", "port": 443, "remark": "Default",
			}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Inbound{}).Where("id = ?", 2).Updates(map[string]any{
				"remark": "DE / Route B", "stream_settings": `{"network":"xhttp","security":"none","xhttpSettings":{"path":"/share","mode":"auto","host":"edge-b.example","xPaddingBytes":"100-500"},"externalProxy":[{"dest":"edge-b.example","port":8443,"forceTls":"same","remark":""},{"dest":"public-proxy.example","port":443,"forceTls":"tls","remark":"Proxy"}]}`,
			}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&xray.ClientTraffic{InboundId: 2, Email: "e08-b", Enable: true, Down: 17}).Error; err != nil {
				t.Fatal(err)
			}

			rec := getTun(t, engine, "/sub/e08-demo", nil)
			res := rec.Result()
			if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
				!slices.Equal(res.Header.Values("Subscription-Userinfo"), []string{"upload=0; download=17; total=0; expire=0"}) {
				t.Fatal("legacy profile list status or headers changed")
			}
			want := string(golden)
			if encrypt == "true" {
				want = base64.StdEncoding.EncodeToString(golden)
			}
			if rec.Body.String() != want {
				t.Fatal("legacy SUBController bytes differ from the shared VLESS-list fixture")
			}
		})
	}
}
