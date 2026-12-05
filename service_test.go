package main

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/text/encoding/charmap"
)

const testRUC = "20900000001"
const testToken = "test-token-with-24-characters"

func TestPadronSnapshot(t *testing.T) {
	p, archives := samplePadron(t)
	before, _, err := p.lookup(t.Context(), testRUC)
	if err != nil || before == nil || before.Name != "EMPRESA ÁRBOL" || before.Address["nombre_de_via"] != "PERÚ" ||
		len(before.Annexes) != 1 || before.Annexes[0]["ubigeo"] != "150102" {
		t.Fatalf("primera versión: %#v, %v", before, err)
	}
	if err := p.update(t.Context(), archives, ""); err != nil {
		t.Fatal(err)
	}
	writeZip(t, filepath.Join(archives, annexArchive), "RUC|UBIGEO|DIRECCIÓN|\ninvalid|150102|ANEXO|\n")
	if err := p.update(t.Context(), archives, ""); err == nil {
		t.Fatal("se publicó un padrón truncado")
	}
	reopened := openPadron(t.Context(), p.dir)
	defer reopened.close()
	item, snap, err := reopened.lookup(t.Context(), testRUC)
	if err != nil || item == nil || snap == nil || snap.Taxpayers != 1 || snap.Annexes != 1 || len(item.Annexes) != 1 {
		t.Fatalf("padrón previo perdido al reiniciar: %#v, %#v, %v", item, snap, err)
	}
	writeZip(t, filepath.Join(archives, annexArchive), "RUC|UBIGEO|DIRECCIÓN|\n"+testRUC+"|140101|ANEXO NUEVO|\n")
	if err := p.update(t.Context(), archives, ""); err != nil {
		t.Fatal(err)
	}
	item, _, err = p.lookup(t.Context(), testRUC)
	if err != nil || item.Annexes[0]["ubigeo"] != "140101" {
		t.Fatalf("no se publicó la versión nueva: %#v, %v", item, err)
	}
	writeZip(t, filepath.Join(archives, mainArchive), mainHeader+
		testRUC+"|EMPRESA|ÁRBOL|ACTIVO|HABIDO|150101|AV.|PERÚ|-|-|400|-|-|-|-||\n"+
		"20900000002|OTRA EMPRESA|ACTIVO|HABIDO|150101|AV.|PERÚ|-|-|400|1|2|3|4|-|-|\n"+
		"abcd0000001|OMITIDO|ACTIVO|HABIDO|-|-|-|-|-|-|-|-|-|-|-|\n")
	if err := p.update(t.Context(), archives, ""); err != nil {
		t.Fatal(err)
	}
	item, snap, err = p.lookup(t.Context(), testRUC)
	if err != nil || item == nil || item.Name != "EMPRESA|ÁRBOL" || snap.Skipped != 1 {
		t.Fatalf("nombre con separador o fila omitida: %#v, %#v, %v", item, snap, err)
	}
	item, _, err = p.lookup(t.Context(), "20900000002")
	if err != nil || item == nil || item.Ubigeo != "150101" || item.Address["sin_desglosar"] == "" {
		t.Fatalf("dirección con separador: %#v, %v", item, err)
	}
}

func TestPadronBatchAndRemainder(t *testing.T) {
	p, archives := samplePadron(t)
	var rows strings.Builder
	rows.WriteString(mainHeader)
	for i := 1; i <= 129; i++ {
		fmt.Fprintf(&rows, "209%08d|EMPRESA %d|ACTIVO|HABIDO|150101|-|-|-|-|-|-|-|-|-|-|\n", i, i)
	}
	rows.WriteString(testRUC + "|SEGUNDA VERSIÓN|ACTIVO|HABIDO|150101|-|-|-|-|-|-|-|-|-|-|\n")
	writeZip(t, filepath.Join(archives, mainArchive), rows.String())
	if err := p.update(t.Context(), archives, ""); err != nil {
		t.Fatal(err)
	}
	for _, number := range []int{1, 128, 129} {
		item, snap, err := p.lookup(t.Context(), fmt.Sprintf("209%08d", number))
		if err != nil || item == nil || item.Name != fmt.Sprintf("EMPRESA %d", number) || snap.Taxpayers != 129 || snap.Duplicate != 1 {
			t.Fatalf("fila %d del lote perdida: %#v, %#v, %v", number, item, snap, err)
		}
	}
}

func completeSections(ruc string, at time.Time) map[string]detail {
	sections := make(map[string]detail, len(sunatSections))
	for _, section := range sunatSections {
		sections[section.key] = detail{Status: "sin_datos", FetchedAt: at, Data: []table{}}
	}
	sections["ficha"] = detail{Status: "disponible", FetchedAt: at,
		Data: map[string]any{
			"ruc": ruc, "razon_social": "EMPRESA ÁRBOL", "tipo_contribuyente": "EMPRESA",
			"estado_del_contribuyente": "ACTIVO", "condicion_del_contribuyente": "HABIDO", "domicilio_fiscal": "-",
		}}
	sections["trabajadores"] = detail{Status: "disponible", FetchedAt: at,
		Data: []table{{Columns: []string{"Trabajadores"}, Rows: [][]string{{"3"}}}}}
	return sections
}

func TestAPICompleteCaptureAndCache(t *testing.T) {
	p, _ := samplePadron(t)
	cache := &memoryCache{}
	a := api{token: testToken, padron: p, cache: cache, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	a.online = func(ctx context.Context, ruc string) sunatResult {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return sunatResult{sections: completeSections(ruc, time.Now())}
	}
	handle := a.handler()
	first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- perform(handle, testRUC, testToken) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no arrancó la consulta")
	}
	go func() { second <- perform(handle, testRUC, testToken) }()
	close(release)
	for _, result := range []*httptest.ResponseRecorder{<-first, <-second, perform(handle, testRUC, testToken)} {
		var body struct {
			Padron   *snapshot         `json:"padron"`
			Taxpayer *taxpayer         `json:"contribuyente"`
			Sections map[string]detail `json:"detalle_sunat"`
		}
		if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if result.Code != 200 || body.Padron == nil || body.Taxpayer == nil ||
			(cacheEntry{Sections: body.Sections}).captureTime(testRUC, time.Now()).IsZero() {
			t.Fatalf("captura completa: %d %s", result.Code, result.Body)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("%d llamadas a SUNAT", calls.Load())
	}
	if result := perform(handle, testRUC, "bad"); result.Code != 401 {
		t.Fatalf("token incorrecto: %d", result.Code)
	}
	if result := perform(handle, "123", testToken); result.Code != 400 {
		t.Fatalf("RUC incorrecto: %d", result.Code)
	}
}

func TestAPIRejectsIncompleteCaptures(t *testing.T) {
	p, _ := samplePadron(t)
	for _, tc := range []struct {
		name   string
		change func(map[string]detail)
	}{
		{"falta sección", func(s map[string]detail) { delete(s, "deuda_coactiva") }},
		{"RUC equivocado", func(s map[string]detail) { s["ficha"].Data.(map[string]any)["ruc"] = "20900000002" }},
		{"sin razón social", func(s map[string]detail) { delete(s["ficha"].Data.(map[string]any), "razon_social") }},
		{"ficha sin estado", func(s map[string]detail) { delete(s["ficha"].Data.(map[string]any), "estado_del_contribuyente") }},
		{"estado indisponible", func(s map[string]detail) {
			v := s["deuda_coactiva"]
			v.Status = "indisponible"
			s["deuda_coactiva"] = v
		}},
		{"disponible sin datos", func(s map[string]detail) { v := s["trabajadores"]; v.Data = []table{}; s["trabajadores"] = v }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &memoryCache{}
			a := api{token: testToken, padron: p, cache: cache, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
			sections := completeSections(testRUC, time.Now())
			tc.change(sections)
			if err := cache.write(t.Context(), testRUC, cacheEntry{Sections: sections}); err != nil {
				t.Fatal(err)
			}
			var calls int
			a.online = func(context.Context, string) sunatResult { calls++; return sunatResult{sections: sections} }
			handler := a.handler()
			assertUnavailable(t, perform(handler, testRUC, testToken))
			assertUnavailable(t, perform(handler, testRUC, testToken))
			// One read of a malformed stored capture and one attempt; only cooldown metadata is published.
			if calls != 1 || cache.writes[testRUC] != 1 || cache.writes[testRUC+":reintento"] != 1 {
				t.Fatalf("llamadas=%d, escrituras=%v", calls, cache.writes)
			}
		})
	}
}

func TestAPIRefreshPreservesWholeCapture(t *testing.T) {
	p, _ := samplePadron(t)
	cache := &memoryCache{}
	old := time.Now().Add(-48 * time.Hour)
	if err := cache.write(t.Context(), testRUC, cacheEntry{Sections: completeSections(testRUC, old)}); err != nil {
		t.Fatal(err)
	}
	a := api{token: testToken, padron: p, cache: cache, ttl: 24 * time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
	var calls int
	a.online = func(context.Context, string) sunatResult {
		calls++
		newItems := completeSections(testRUC, time.Now())
		delete(newItems, "trabajadores")
		return sunatResult{sections: newItems}
	}
	handle := a.handler()
	for range 2 {
		result := perform(handle, testRUC, testToken)
		var got struct {
			QueriedAt time.Time `json:"consulta_sunat_en"`
			Sections  map[string]struct {
				Stale bool `json:"desactualizado"`
			} `json:"detalle_sunat"`
		}
		if err := json.Unmarshal(result.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if result.Code != 200 || !got.QueriedAt.Equal(old) || len(got.Sections) != len(sunatSections) {
			t.Fatalf("se mezclaron capturas: %s", result.Body)
		}
		for _, s := range got.Sections {
			if !s.Stale {
				t.Fatal("falta la marca desactualizado")
			}
		}
	}
	if calls != 1 || cache.writes[testRUC] != 1 {
		t.Fatalf("llamadas=%d, escrituras=%v", calls, cache.writes)
	}
	a.online = nil
	if got := perform(handle, testRUC, testToken); got.Code != 200 {
		t.Fatalf("captura utilizable sin portal: %d", got.Code)
	}
	expired := completeSections(testRUC, time.Now().Add(-8*24*time.Hour))
	if err := cache.write(t.Context(), testRUC, cacheEntry{Sections: expired}); err != nil {
		t.Fatal(err)
	}
	assertUnavailable(t, perform(handle, testRUC, testToken))
	cache.err = errors.New("Redis no disponible")
	assertUnavailable(t, perform(handle, testRUC, testToken))
}

func TestAPIPortalConfirmsAbsence(t *testing.T) {
	p, _ := samplePadron(t)
	a := api{token: testToken, padron: p, cache: &memoryCache{}, ttl: time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1)}
	var calls int
	a.online = func(context.Context, string) sunatResult { calls++; return sunatResult{absent: true} }
	handler := a.handler()
	for range 2 {
		result := perform(handler, "20900000000", testToken)
		if result.Code != 404 || strings.TrimSpace(result.Body.String()) != `{"error":"ruc_no_encontrado"}` {
			t.Fatalf("ausencia: %d %s", result.Code, result.Body)
		}
	}
	if calls != 1 {
		t.Fatalf("caché de ausencia: %d llamadas", calls)
	}
	assertUnavailable(t, perform(handler, testRUC, testToken))
}

func assertUnavailable(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != 503 || strings.TrimSpace(response.Body.String()) != `{"error":"fuentes_indisponibles"}` {
		t.Fatalf("se esperaba error sin datos: %d %s", response.Code, response.Body)
	}
}

func TestConsultaAntesDelPadron(t *testing.T) {
	p := openPadron(t.Context(), t.TempDir())
	t.Cleanup(p.close)
	a := api{
		token: testToken, padron: p, cache: &memoryCache{},
		ttl: 24 * time.Hour, timeout: time.Second, limiter: semaphore.NewWeighted(1),
	}
	var calls int
	pauseUntil := time.Now().Add(3 * time.Minute)
	a.online = func(context.Context, string) sunatResult {
		calls++
		return sunatResult{sections: completeSections(testRUC, time.Now()), pauseUntil: pauseUntil}
	}
	handler := a.handler()
	for path, expected := range map[string]int{"/health/live": 200, "/health": 503} {
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, httptest.NewRequest(http.MethodGet, path, nil))
		if result.Code != expected {
			t.Fatalf("%s: se esperaba HTTP %d, se obtuvo %d", path, expected, result.Code)
		}
	}
	assertUnavailable(t, perform(handler, testRUC, testToken))
	a.cache = &memoryCache{}
	assertUnavailable(t, perform(handler, "20900000002", testToken))
	if calls != 1 {
		t.Fatalf("la pausa del portal se perdió: %d llamadas", calls)
	}
}

func TestPublicPortalScraper(t *testing.T) {
	var actions []string
	transport := fixtureTransport(func(r *http.Request) (string, int) {
		if r.Method == http.MethodGet {
			return `<form action="/consulta" method="post">
				<input name="accion" type="hidden"><input id="txtRuc" name="search1">
				</form>`, 200
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		action := r.Form.Get("accion")
		actions = append(actions, action)
		if r.Form.Get("nroRuc") != testRUC {
			t.Fatalf("formulario RUC: %v", r.Form)
		}
		switch action {
		case "consPorRuc":
			return `<div class="list-group-item"><h4>Número de RUC:</h4>` + testRUC + ` - EMPRESA ÁRBOL</div>` + testFichaFields + `
				<button onclick="query('getinfHis')">Histórico</button>
				<button onclick="query('getCantTrab')">Trabajadores</button>
				<input type="hidden" name="accion" value="getReactivaPeru">
				<div hidden><a href="?accion=getReactivaPeru">Reactiva</a></div>
				<template><button value="getReactivaPeru">Reactiva</button></template>
				<button disabled value="getReactivaPeru">Reactiva</button>
				<button onclick="query('getInfoDC')">Deuda Coactiva</button>`, 200
		case "getinfHis":
			return validSectionPage(action), 200
		case "getCantTrab":
			return `<h3>Trabajadores</h3><table><tr><th>Período</th><th>Trabajadores</th></tr><tr><td>2026-11</td><td>3</td></tr></table>`, 200
		default:
			return "", 503
		}
	})
	online := sunatOnline("https://example.test/inicio", transport, 0)
	result := online(t.Context(), testRUC)
	data := result.sections
	if result.absent || data["ficha"].Status != "disponible" || data["trabajadores"].Status != "disponible" ||
		data["historico"].Status != "disponible" || len(data) != 3 || len(actions) != 3 {
		t.Fatalf("resultado incompleto o mal clasificado: %v, %v", data, actions)
	}
	challenge := sunatOnline("https://example.test/inicio", fixtureTransport(func(r *http.Request) (string, int) {
		if r.Method != http.MethodGet {
			t.Fatal("se intentó enviar un formulario protegido")
		}
		return `<form><input id="txtRuc" name="search1"><div class="g-recaptcha"></div></form>`, 200
	}), 1)
	if result := challenge(t.Context(), testRUC); result.sections != nil || result.absent {
		t.Fatal("la verificación humana debe marcarse como indisponible")
	}
}

func TestPadronCatalogAndRedisProtocol(t *testing.T) {
	client := &http.Client{Transport: fixtureTransport(func(*http.Request) (string, int) {
		return `Actualizado al 03/12/2026
		<a href="http://www2.sunat.gob.pe/padron_reducido_ruc.zip">RUC</a>
		<a href="padron_reducido_local_anexo.zip">Locales</a>`, 200
	})}
	links, date, err := padronLinks(t.Context(), client, publicPadronURL)
	if err != nil || date != "2026-12-03" || links[0] != "https://www2.sunat.gob.pe/"+mainArchive ||
		links[1] != "https://www.sunat.gob.pe/descargaPRR/"+annexArchive {
		t.Fatalf("índice: %v %s %v", links, date, err)
	}
	for _, input := range []struct {
		wire string
		want string
		fail bool
	}{
		{"$-1\r\n", "", false},
		{"+OK\r\n", "", false},
		{"$5\r\n[1,2]\r\n", "[1,2]", false},
		{"$5\r\na\r\n", "", true},
		{"$999999999\r\n", "", true},
		{"-ERR offline\r\n", "", true},
	} {
		result, err := redisReply(bufio.NewReader(strings.NewReader(input.wire)))
		if (err != nil) != input.fail || string(result) != input.want {
			t.Fatalf("RESP %q: %q %v", input.wire, result, err)
		}
	}
}

func TestOfficialPadron(t *testing.T) {
	archives := os.Getenv("SUNAT_TEST_ARCHIVES")
	if archives == "" {
		t.Skip("se necesitan los ZIP oficiales para esta prueba")
	}
	started := time.Now()
	p := openPadron(t.Context(), t.TempDir())
	defer p.close()
	if err := p.update(t.Context(), archives, ""); err != nil {
		t.Fatal(err)
	}
	item, snap, err := p.lookup(t.Context(), "20131312955")
	if err != nil || item == nil || len(item.Annexes) == 0 {
		t.Fatalf("la ficha oficial de SUNAT debe tener locales: encontrado=%t, err=%v", item != nil, err)
	}
	t.Logf("%d contribuyentes y %d locales importados en %s", snap.Taxpayers, snap.Annexes, time.Since(started).Round(time.Second))
	a := api{token: testToken, padron: p}
	request := perform(a.handler(), "20131312955", testToken)
	assertUnavailable(t, request)
}

func BenchmarkConsulta(b *testing.B) {
	p, _ := samplePadron(b)
	cache := &memoryCache{}
	if err := cache.write(b.Context(), testRUC, cacheEntry{Sections: completeSections(testRUC, time.Now())}); err != nil {
		b.Fatal(err)
	}
	a := api{token: testToken, padron: p, cache: cache, ttl: 24 * time.Hour, timeout: time.Second}
	handle := a.handler()
	for b.Loop() {
		result := perform(handle, testRUC, testToken)
		if result.Code != 200 {
			b.Fatal(result.Code)
		}
	}
}

func samplePadron(t testing.TB) (*padron, string) {
	t.Helper()
	dir := t.TempDir()
	writeZip(t, filepath.Join(dir, mainArchive), mainHeader+
		fmt.Sprintf("%s|EMPRESA ÁRBOL|ACTIVO|HABIDO|150101|AV.|PERÚ|-|-|400|-|-|-|-||\n", testRUC))
	writeZip(t, filepath.Join(dir, annexArchive), " RUC|UBIGEO|TIPO DE VÍA|NOMBRE DE VÍA|CÓDIGO DE ZONA|TIPO DE ZONA|NÚMERO|KILÓMETRO|INTERIOR|LOTE|DEPARTAMENTO|MANZANA|\n"+
		fmt.Sprintf("%s|150102|JR.|FICCIÓN|-|-|22|-|-|-|-|-|\n", testRUC))
	p := openPadron(context.Background(), t.TempDir())
	t.Cleanup(p.close)
	if err := p.update(context.Background(), dir, ""); err != nil {
		t.Fatal(err)
	}
	return p, dir
}

const mainHeader = "RUC|NOMBRE O RAZÓN SOCIAL|ESTADO DEL CONTRIBUYENTE|CONDICIÓN DE DOMICILIO|UBIGEO|TIPO DE VÍA|NOMBRE DE VÍA|CÓDIGO DE ZONA|TIPO DE ZONA|NÚMERO|INTERIOR|LOTE|DEPARTAMENTO|MANZANA|KILÓMETRO|\n"

func writeZip(t testing.TB, path, content string) {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	archive := zip.NewWriter(file)
	entry, err := archive.Create("padron.txt")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := charmap.ISO8859_1.NewEncoder().String(content)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(entry, encoded); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
}

func perform(handler http.Handler, ruc, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/v1/ruc/"+ruc, nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

type memoryCache struct {
	mu     sync.Mutex
	items  map[string][]byte
	writes map[string]int
	err    error
}

func (c *memoryCache) read(_ context.Context, key string) (cacheEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var item cacheEntry
	if c.err != nil || len(c.items[key]) == 0 {
		return item, c.err
	}
	err := json.Unmarshal(c.items[key], &item)
	return item, err
}

func (c *memoryCache) write(_ context.Context, key string, item cacheEntry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if c.items == nil {
		c.items = make(map[string][]byte)
		c.writes = make(map[string]int)
	}
	var err error
	c.items[key], err = json.Marshal(item)
	c.writes[key]++
	return err
}

type fixtureTransport func(*http.Request) (string, int)

func (f fixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	body, status := f(request)
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: request,
	}, nil
}
