package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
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
	start := time.Now().Truncate(time.Second)
	if captured := verifyColdAndCached(t, a); captured.Before(start) {
		t.Fatalf("la fecha de la consulta a SUNAT es anterior a esta ejecución: %s", captured)
	}
}

func TestSUNATCaptureRedis(t *testing.T) {
	a := acceptanceAPI(t)
	calls := 0
	a.online = sunatOnline("https://portal.example.test/inicio", fixtureTransport(func(r *http.Request) (string, int) {
		calls++
		if r.Method == http.MethodGet {
			return retryForm, http.StatusOK
		}
		action := r.PostFormValue("accion")
		if action == "consPorRuc" {
			return fullPortalFicha(r.PostFormValue("nroRuc")), http.StatusOK
		}
		return validSectionPage(action), http.StatusOK
	}), 0)
	verifyColdAndCached(t, a)
	if calls != 1+len(sunatSections) {
		t.Fatalf("se esperaba una consulta por página del portal, se hicieron %d llamadas", calls)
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
	a.online = nil
	if !bytes.Equal(first, query("Redis con el portal desactivado")) {
		t.Fatal("la respuesta recuperada de Redis difiere de la primera respuesta")
	}
	return capture.Fetched
}
