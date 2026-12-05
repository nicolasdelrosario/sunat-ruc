package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

// Isolate each live run while exercising the production Redis serializer and TTL.
type liveCache struct {
	redisCache
	prefix string
}

func (c liveCache) read(ctx context.Context, ruc string) (cacheEntry, error) {
	return c.redisCache.read(ctx, c.prefix+ruc)
}

func (c liveCache) write(ctx context.Context, ruc string, item cacheEntry) error {
	return c.redisCache.write(ctx, c.prefix+ruc, item)
}

const liveRUC = "20611062169"

func acceptanceAPI(t *testing.T) *api {
	t.Helper()
	addr := os.Getenv("SUNAT_TEST_LIVE_REDIS_ADDR")
	if addr == "" {
		t.Skip("requiere SUNAT_TEST_LIVE_REDIS_ADDR y SUNAT_TEST_DATA_DIR")
	}
	dir := os.Getenv("SUNAT_TEST_DATA_DIR")
	if dir == "" {
		t.Fatal("define SUNAT_TEST_DATA_DIR con un padrón importado")
	}
	p := openPadron(t.Context(), dir)
	t.Cleanup(p.close)
	if item, _, err := p.lookup(t.Context(), liveRUC); err != nil || item == nil {
		t.Fatalf("el padrón de prueba debe contener el RUC %s: %v", liveRUC, err)
	}
	cache := liveCache{redisCache{address: addr}, "test:" + rand.Text() + ":"}
	raw, err := cache.command(t.Context(), "GET", cachePrefix+cache.prefix+liveRUC)
	if err != nil || raw != nil {
		t.Fatalf("se esperaba una clave de prueba vacía en Redis: %v", err)
	}
	return &api{token: testToken, padron: p, cache: cache,
		ttl: 24 * time.Hour, timeout: 30 * time.Second, limiter: semaphore.NewWeighted(1)}
}

func TestLiveRUC(t *testing.T) {
	a := acceptanceAPI(t)
	a.online = sunatOnline(publicSUNATURL, nil, 1)
	baseURL, key := os.Getenv("SUNAT_GATEWAY_URL"), os.Getenv("SUNAT_GATEWAY_API_KEY")
	if err := validateGatewayConfig(baseURL, key); err != nil {
		t.Fatal(err)
	}
	var gatewayUsed bool
	var cached *bool
	if baseURL != "" {
		fetch := gatewayOnline(baseURL, key, nil)
		a.gateway = func(ctx context.Context, ruc string) sunatResult {
			result := fetch(ctx, ruc)
			gatewayUsed, cached = true, result.gatewayCached
			return result
		}
	}
	start := time.Now().Truncate(time.Second)
	captured := verifyColdAndCached(t, a)
	if gatewayUsed {
		if cached == nil {
			t.Fatal("el gateway no indicó si respondió desde su caché")
		}
		t.Logf("fuente=gateway desde_cache=%t consultado_en=%s", *cached, captured.Format(time.RFC3339Nano))
		if *cached {
			return
		}
	} else {
		t.Logf("fuente=sunat consultado_en=%s", captured.Format(time.RFC3339Nano))
	}
	if captured.Before(start) {
		t.Fatal("la fecha de la consulta nueva es anterior a esta ejecución")
	}
}

func TestGatewayFallbackRedis(t *testing.T) {
	a := acceptanceAPI(t)
	captured := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	directCalls, gatewayCalls := 0, 0
	a.online = sunatOnline("https://portal.example.test", fixtureTransport(func(*http.Request) (string, int) {
		directCalls++
		return "", http.StatusForbidden
	}), 0)
	a.gateway = gatewayOnline("https://gateway.example.test/scraper-sunat", "clave-de-prueba", retryTransport(func(r *http.Request) (*http.Response, error) {
		gatewayCalls++
		return gatewayHTTPResponse(r, http.StatusOK, validGatewayFixture(liveRUC, captured)), nil
	}))
	got := verifyColdAndCached(t, a)
	if !got.Equal(captured) || directCalls != 1 || gatewayCalls != 1 {
		t.Fatalf("fecha de consulta %s, llamadas al portal %d y al gateway %d", got, directCalls, gatewayCalls)
	}
}

func gatewayHTTPResponse(r *http.Request, status int, body []byte) *http.Response {
	return &http.Response{
		Request: r, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(body)),
	}
}

func TestAPIRejectsInvalidGatewayResponse(t *testing.T) {
	p, _ := samplePadron(t)
	at := time.Now().UTC().Add(-time.Minute)
	full := validGatewayFixture(testRUC, at)
	var partial map[string]any
	if err := json.Unmarshal(full, &partial); err != nil {
		t.Fatal(err)
	}
	partial["secciones"] = partial["secciones"].([]any)[1:]
	delete(partial["data"].(map[string]any)["extra_info"].(map[string]any), "getinfHis")
	nineSections, err := json.Marshal(partial)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		status int
		body   []byte
	}{
		{"nueve_secciones", http.StatusOK, nineSections},
		{"otro_ruc", http.StatusOK, validGatewayFixture(gatewayTestRUC, at)},
		{"acceso_denegado", http.StatusForbidden, full},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &memoryCache{}
			a := api{token: testToken, padron: p, cache: cache, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
			calls := 0
			a.gateway = gatewayOnline("https://gateway.example.test", "clave-de-prueba", retryTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return gatewayHTTPResponse(r, tc.status, tc.body), nil
			}))
			assertUnavailable(t, perform(a.handler(), testRUC, testToken))
			if calls != 1 || cache.writes[testRUC] != 0 || cache.writes[gatewayTestRUC] != 0 {
				t.Fatalf("llamadas al gateway=%d, escrituras en caché=%v", calls, cache.writes)
			}
		})
	}
}

func verifyColdAndCached(t *testing.T, a *api) time.Time {
	t.Helper()
	query := func(source string) []byte {
		t.Helper()
		res := perform(a.handler(), liveRUC, testToken)
		if res.Code != http.StatusOK {
			t.Fatalf("consulta desde %s: HTTP %d", source, res.Code)
		}
		return res.Body.Bytes()
	}
	first := query("caché local fría")
	var capture struct {
		RUC      string            `json:"ruc"`
		Record   *taxpayer         `json:"contribuyente"`
		Padron   *snapshot         `json:"padron"`
		Fetched  time.Time         `json:"consulta_sunat_en"`
		Sections map[string]detail `json:"detalle_sunat"`
	}
	if err := json.Unmarshal(first, &capture); err != nil {
		t.Fatal(err)
	}
	if capture.RUC != liveRUC || capture.Record == nil || capture.Record.Name == "" || capture.Padron == nil ||
		capture.Padron.Version == "" || capture.Fetched.IsZero() || len(capture.Sections) != 11 {
		t.Fatal("captura incompleta")
	}
	for _, section := range sunatSections {
		d := capture.Sections[section.key]
		if d.FetchedAt.IsZero() || (section.key != "ficha" && !d.confirmedSection()) {
			t.Fatalf("sección sin verificar: %s", section.key)
		}
	}
	ficha, _ := capture.Sections["ficha"].Data.(map[string]any)
	name, _ := ficha["razon_social"].(string)
	if capture.Sections["ficha"].Status != "disponible" || ficha["ruc"] != liveRUC || name == "" {
		t.Fatal("la ficha no corresponde al RUC solicitado")
	}
	a.online, a.gateway = nil, nil
	if !bytes.Equal(first, query("Redis con ambas fuentes desactivadas")) {
		t.Fatal("la respuesta recuperada de Redis difiere de la primera respuesta")
	}
	return capture.Fetched
}
