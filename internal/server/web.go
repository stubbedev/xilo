package server

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"net/http"
	"path"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/templui/templui/utils"
)

//go:embed static
var staticFS embed.FS

// registerStatic serves the embedded assets as EXACT routes. A /static/ subtree
// would be ambiguous with the root /{cache}/… wildcard (e.g.
// /static/nix-cache-info matches both), so each file is its own literal path,
// which the router treats as strictly more specific.
func (s *Server) registerStatic(mux *http.ServeMux) {
	types := map[string]string{".css": "text/css; charset=utf-8", ".js": "application/javascript; charset=utf-8", ".svg": "image/svg+xml"}
	versions := map[string]string{}
	for _, name := range []string{"xilo-tw.css", "htmx.min.js", "htmx-preload.js", "idiomorph.min.js", "favicon.svg"} {
		data, err := staticFS.ReadFile("static/" + name)
		if err != nil {
			panic(err)
		}
		ct := types[path.Ext(name)]
		sum := sha256.Sum256(data)
		short := hex.EncodeToString(sum[:8])
		versions[name] = short
		etag := `"` + short + `"`
		mux.HandleFunc("GET /static/"+name, func(w http.ResponseWriter, r *http.Request) {
			// Revalidate every time via ETag: dev sees edits immediately, prod
			// still avoids re-transfer via cheap 304s.
			w.Header().Set(api.HeaderContentType, ct)
			w.Header().Set(api.HeaderETag, etag)
			w.Header().Set(api.HeaderCacheControl, "no-cache")
			if r.Header.Get(api.HeaderIfNoneMatch) == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Write(data)
		})
	}
	views.SetAssetVersions(versions)
	// Serve templui component JavaScript (dialog, dropdown, selectbox, …) under
	// /templui/js/. URLs are versioned per server start, so long-cache is safe.
	utils.SetupScriptRoutes(mux, false)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
