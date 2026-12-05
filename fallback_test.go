package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

func TestFallbackSharesDeadlineAndCachesGatewayCapture(t *testing.T) {
	p, _ := samplePadron(t)
	cache := &memoryCache{}
	a := api{token: testToken, padron: p, cache: cache, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
	var calls []string
	var directStart, directDeadline, gatewayDeadline time.Time
	a.online = func(ctx context.Context, ruc string) sunatResult {
		calls = append(calls, "sunat")
		directStart = time.Now()
		directDeadline, _ = ctx.Deadline()
		sections := completeSections(ruc, time.Now())
		delete(sections, "historico")
		return sunatResult{sections: sections, pauseUntil: time.Now().Add(time.Minute)}
	}
	at := time.Now().Add(-time.Minute)
	a.gateway = func(ctx context.Context, ruc string) sunatResult {
		calls = append(calls, "gateway")
		gatewayDeadline, _ = ctx.Deadline()
		return sunatResult{sections: completeSections(ruc, at)}
	}

	start := time.Now()
	handler := a.handler()
	for range 2 {
		response := perform(handler, testRUC, testToken)
		var got struct {
			Sections map[string]detail `json:"detalle_sunat"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || len(got.Sections) != len(sunatSections) {
			t.Fatalf("captura incompleta del respaldo: %d %s", response.Code, response.Body)
		}
		for key, section := range got.Sections {
			if !section.FetchedAt.Equal(at) {
				t.Fatalf("fecha distinta a la del respaldo en %s: %v", key, section.FetchedAt)
			}
		}
	}
	if !slices.Equal(calls, []string{"sunat", "gateway"}) || cache.writes[testRUC] != 1 {
		t.Fatalf("orden o reutilización incorrectos: llamadas %v, escrituras %v", calls, cache.writes)
	}
	// The direct query gets at most a third of the time remaining after reading Redis.
	if directDeadline.IsZero() || directDeadline.Sub(directStart) > a.timeout/3 || !gatewayDeadline.After(directDeadline) || gatewayDeadline.Before(start.Add(a.timeout)) {
		t.Fatalf("plazos inesperados: directo %v, respaldo %v, inicio %v", directDeadline, gatewayDeadline, start)
	}

	// A blocked portal and its per-RUC retry entry must both allow another gateway attempt.
	cache.mu.Lock()
	delete(cache.items, testRUC)
	cache.mu.Unlock()
	if got := perform(handler, testRUC, testToken); got.Code != http.StatusOK || !slices.Equal(calls, []string{"sunat", "gateway", "gateway"}) {
		t.Fatalf("la pausa del portal afectó al respaldo: %d, llamadas %v", got.Code, calls)
	}
}

func TestGatewayPauseLeavesDirectDeadlineIntact(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	want, _ := ctx.Deadline()
	a := api{cache: &memoryCache{}, ttl: time.Hour, limiter: semaphore.NewWeighted(1)}
	pause := want.Add(time.Minute)
	a.gatewayBackoff.Store(&pause)
	a.gateway = func(context.Context, string) sunatResult {
		t.Fatal("se consultó el respaldo durante su pausa")
		return sunatResult{}
	}
	a.online = func(ctx context.Context, ruc string) sunatResult {
		if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(want) {
			t.Fatalf("plazo directo %v, se esperaba %v", deadline, want)
		}
		return sunatResult{sections: completeSections(ruc, time.Now())}
	}
	if got := a.details(ctx, testRUC, true); got.captureTime(testRUC, time.Now()).IsZero() {
		t.Fatal("la pausa del respaldo impidió la consulta directa")
	}
}

func TestFallbackPreservesNewerCapture(t *testing.T) {
	cache := &memoryCache{}
	a := api{cache: cache, ttl: time.Hour, limiter: semaphore.NewWeighted(1)}
	newest := time.Now().Add(-2 * time.Hour)
	if err := cache.write(t.Context(), testRUC, cacheEntry{Sections: completeSections(testRUC, newest)}); err != nil {
		t.Fatal(err)
	}
	a.online = func(context.Context, string) sunatResult { return sunatResult{} }
	var calls int
	a.gateway = func(context.Context, string) sunatResult {
		calls++
		return sunatResult{sections: completeSections(testRUC, newest.Add(-time.Hour))}
	}
	for range 2 {
		got := a.details(t.Context(), testRUC, true)
		if !got.captureTime(testRUC, time.Now()).Equal(newest) {
			t.Fatal("el respaldo reemplazó una captura más reciente")
		}
	}
	if cache.writes[testRUC] != 1 || calls != 1 {
		t.Fatalf("escrituras %v, consultas al respaldo %d", cache.writes, calls)
	}
}

func TestFallbackCannotConfirmAbsenceOrPublishInvalidSections(t *testing.T) {
	p, _ := samplePadron(t)
	for _, tc := range []struct {
		name       string
		makeResult func(string) sunatResult
	}{
		{"ausencia no autorizada", func(string) sunatResult { return sunatResult{absent: true} }},
		{"error 403", func(string) sunatResult {
			return sunatResult{stage: "consulta", failure: "http", httpStatus: http.StatusForbidden}
		}},
		{"error 404", func(string) sunatResult {
			return sunatResult{stage: "consulta", failure: "http", httpStatus: http.StatusNotFound}
		}},
		{"respuesta parcial", func(ruc string) sunatResult {
			sections := completeSections(ruc, time.Now())
			delete(sections, "ficha")
			return sunatResult{sections: sections}
		}},
		{"captura futura", func(ruc string) sunatResult {
			return sunatResult{sections: completeSections(ruc, time.Now().Add(time.Hour))}
		}},
		{"captura caducada", func(ruc string) sunatResult {
			return sunatResult{sections: completeSections(ruc, time.Now().Add(-staleTTL))}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const missingRUC = "20900000000"
			cache := &memoryCache{}
			a := api{token: testToken, padron: p, cache: cache, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
			a.online = func(ctx context.Context, ruc string) sunatResult {
				sections := completeSections(ruc, time.Now())
				delete(sections, "trabajadores")
				return sunatResult{sections: sections}
			}
			a.gateway = func(ctx context.Context, ruc string) sunatResult { return tc.makeResult(ruc) }
			handler := a.handler()
			for _, ruc := range []string{missingRUC, testRUC} {
				assertUnavailable(t, perform(handler, ruc, testToken))
				if cache.writes[ruc] != 0 {
					t.Fatal("se guardó una captura inválida")
				}
			}
		})
	}
}

func TestFallbackChecksPadronBeforeUsingPortalAbsence(t *testing.T) {
	p, _ := samplePadron(t)
	a := &api{token: testToken, padron: p, cache: &memoryCache{}, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
	verifyFallbackWithPortalAbsence(t, a, testRUC)
}

func TestFallbackPortalAbsenceRedis(t *testing.T) {
	verifyFallbackWithPortalAbsence(t, acceptanceAPI(t), liveRUC)
}

func verifyFallbackWithPortalAbsence(t *testing.T, a *api, knownRUC string) {
	t.Helper()
	directCalls, gatewayCalls := 0, 0
	a.online = func(context.Context, string) sunatResult {
		directCalls++
		return sunatResult{absent: true}
	}
	a.gateway = func(_ context.Context, ruc string) sunatResult {
		gatewayCalls++
		return sunatResult{sections: completeSections(ruc, time.Now())}
	}
	handler := a.handler()
	if got := perform(handler, knownRUC, testToken); got.Code != http.StatusOK {
		t.Fatalf("la ausencia del portal impidió el respaldo para un RUC del padrón: %d", got.Code)
	}
	negative, err := a.cache.read(t.Context(), knownRUC+":reintento")
	if err != nil || !time.Now().Before(negative.AbsentUntil) {
		t.Fatal("faltó el negativo en caché del portal")
	}
	// Keep the portal's confirmed absence, forcing a second lookup of the capture.
	if err := a.cache.write(t.Context(), knownRUC, cacheEntry{}); err != nil {
		t.Fatal(err)
	}
	if got := perform(handler, knownRUC, testToken); got.Code != http.StatusOK || directCalls != 1 || gatewayCalls != 2 {
		t.Fatalf("negativo en caché con padrón positivo: HTTP %d, SUNAT %d, respaldo %d", got.Code, directCalls, gatewayCalls)
	}
	for range 2 {
		if got := perform(handler, "00000000000", testToken); got.Code != http.StatusNotFound {
			t.Fatalf("ausencia confirmada sin contradicción: HTTP %d", got.Code)
		}
	}
	if directCalls != 2 || gatewayCalls != 2 {
		t.Fatalf("llamadas tras la ausencia confirmada: SUNAT %d, respaldo %d", directCalls, gatewayCalls)
	}
}
