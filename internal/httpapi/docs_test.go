package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

// /docs and its assets must be fully local: the page used to load Swagger UI
// from unpkg, which breaks when a CDN is blocked or offline.
func TestDocsServesVendoredSwaggerUI(t *testing.T) {
	t.Parallel()
	server := newUnitServer(false)

	recorder := doJSON(t, server, http.MethodGet, "/docs", "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("docs: status = %d, want %d", recorder.Code, http.StatusOK)
	}
	page := recorder.Body.String()
	if strings.Contains(page, "unpkg.com") {
		t.Fatal("docs page still references unpkg.com")
	}
	if !strings.Contains(page, "/docs/assets/swagger-ui.css") ||
		!strings.Contains(page, "/docs/assets/swagger-ui-bundle.js") {
		t.Fatal("docs page does not reference the local assets")
	}

	for _, asset := range []struct {
		name, contentType string
	}{
		{"swagger-ui.css", "text/css"},
		{"swagger-ui-bundle.js", "application/javascript"},
	} {
		recorder := doJSON(t, server, http.MethodGet, "/docs/assets/"+asset.name, "", "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("asset %s: status = %d, want %d", asset.name, recorder.Code, http.StatusOK)
		}
		if got := recorder.Header().Get("Content-Type"); !strings.HasPrefix(got, asset.contentType) {
			t.Fatalf("asset %s: content type = %q, want %q", asset.name, got, asset.contentType)
		}
		if recorder.Body.Len() < 1000 {
			t.Fatalf("asset %s: body is %d bytes, want the real file", asset.name, recorder.Body.Len())
		}
		if cache := recorder.Header().Get("Cache-Control"); !strings.Contains(cache, "immutable") {
			t.Fatalf("asset %s: cache control = %q, want immutable", asset.name, cache)
		}
	}

	// unknown assets answer with the standard 404 envelope
	recorder = doJSON(t, server, http.MethodGet, "/docs/assets/swagger-ui.css.map", "", "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown asset: status = %d, want %d", recorder.Code, http.StatusNotFound)
	}
	if body := decodeErrorEnvelope(t, recorder); body.Code != "not_found" {
		t.Fatalf("unknown asset: code = %q, want not_found", body.Code)
	}
}
