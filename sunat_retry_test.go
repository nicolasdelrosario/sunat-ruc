package main

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	testFichaFields = "<div class='list-group-item'><h4>Tipo Contribuyente:</h4>SOCIEDAD ANONIMA</div>" +
		"<div class='list-group-item'><h4>Estado del Contribuyente:</h4>ACTIVO</div>" +
		"<div class='list-group-item'><h4>Condición del Contribuyente:</h4>HABIDO</div>" +
		"<div class='list-group-item'><h4>Domicilio Fiscal:</h4>-</div>"
	retryForm  = "<form action='/consulta' method='post'><input name='contexto' type='hidden' value='consulta'><input name='search1'></form>"
	retryFicha = "<div class='list-group-item'><h4>Número de RUC:</h4>" + testRUC + " - EMPRESA</div>" + testFichaFields +
		"<button onclick=\"query('getinfHis')\">Histórico</button>" +
		"<button onclick=\"query('getCantTrab')\">Trabajadores</button>" +
		"<button onclick=\"query('getRepLeg')\">Representantes</button>"
)

type retryTransport func(*http.Request) (*http.Response, error)

func (f retryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func retryResponse(request *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: request,
	}
}

func TestSUNATRetrySharesBudgetAndKeepsFormAndCookies(t *testing.T) {
	var calls []string
	transport := retryTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet {
			calls = append(calls, "inicio")
			response := retryResponse(request, http.StatusOK, retryForm)
			response.Header.Set("Set-Cookie", "session=initial; Path=/")
			return response, nil
		}
		if err := request.ParseForm(); err != nil {
			t.Fatal(err)
		}
		action := request.Form.Get("accion")
		calls = append(calls, action)
		if request.Form.Get("nroRuc") != testRUC || request.Form.Get("contexto") != "consulta" {
			t.Fatalf("se perdió el formulario de consulta: %v", request.Form)
		}
		cookie, err := request.Cookie("session")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) == 2 {
			if cookie.Value != "initial" {
				t.Fatal("no llegó la cookie de la sesión inicial")
			}
			response := retryResponse(request, http.StatusBadGateway, "Error temporal")
			response.Header.Set("Set-Cookie", "session=updated; Path=/")
			return response, nil
		}
		if cookie.Value != "updated" {
			t.Fatal("se perdió la cookie actualizada al reintentar")
		}
		switch action {
		case "consPorRuc":
			return retryResponse(request, http.StatusOK, retryFicha), nil
		case "getinfHis":
			return retryResponse(request, http.StatusServiceUnavailable, "Error temporal"), nil
		default:
			return retryResponse(request, http.StatusOK, "<h3>Representantes legales</h3><p>Sin registros</p>"), nil
		}
	})
	got := sunatOnline("https://example.test/inicio", transport, 1)(t.Context(), testRUC)
	if want := []string{"inicio", "consPorRuc", "consPorRuc", "getinfHis"}; !slices.Equal(calls, want) {
		t.Fatalf("llamadas: %v, se esperaba %v", calls, want)
	}
	if got.sections["ficha"].Status != "disponible" || len(got.sections) != 1 || !got.pauseUntil.IsZero() {
		t.Fatalf("resultado del portal: %+v", got)
	}
}

func TestSUNATStopsAfterBlockedDetail(t *testing.T) {
	cases := []struct {
		name, body, retryAfter string
		status                 int
		wait                   time.Duration
	}{
		{name: "prohibido", status: http.StatusForbidden, wait: sunatDefaultPause},
		{name: "limite", status: http.StatusTooManyRequests, retryAfter: "65", wait: 65 * time.Second},
		{name: "desafio", status: http.StatusOK, body: "<input name='captcha'>", wait: sunatDefaultPause},
		{name: "desafio 503", status: http.StatusServiceUnavailable, body: "<p>Verify that you are human</p>", wait: sunatDefaultPause},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			transport := retryTransport(func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodGet {
					calls = append(calls, "inicio")
					return retryResponse(request, http.StatusOK, retryForm), nil
				}
				action := request.FormValue("accion")
				calls = append(calls, action)
				if action == "consPorRuc" {
					return retryResponse(request, http.StatusOK, retryFicha), nil
				}
				response := retryResponse(request, tc.status, tc.body)
				response.Header.Set("Retry-After", tc.retryAfter)
				return response, nil
			})
			start := time.Now()
			got := sunatOnline("https://example.test/inicio", transport, 1)(t.Context(), testRUC)
			if want := []string{"inicio", "consPorRuc", "getinfHis"}; !slices.Equal(calls, want) {
				t.Fatalf("llamadas: %v, se esperaba %v", calls, want)
			}
			pausedAt := got.pauseUntil.Add(-tc.wait)
			if got.sections["ficha"].Status != "disponible" || pausedAt.Before(start) || pausedAt.After(time.Now()) {
				t.Fatalf("resultado parcial del portal: %+v", got)
			}
		})
	}
}

func TestSUNATRetryRespectsDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), sunatRetryDelay/2)
	defer cancel()
	calls := 0
	transport := retryTransport(func(request *http.Request) (*http.Response, error) {
		calls++
		return nil, syscall.ECONNRESET
	})
	got := sunatOnline("https://example.test/inicio", transport, 1)(ctx, testRUC)
	if calls != 1 || got.sections != nil {
		t.Fatalf("se esperaba un solo intento: %d llamadas, resultado %+v", calls, got)
	}
	if !retryableSUNAT(syscall.ECONNRESET) {
		t.Fatal("un reinicio de conexión debería permitir reintento")
	}
}

func TestSUNATRetryAfterDateAndOverflow(t *testing.T) {
	now := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	next := now.Add(time.Minute)
	if got := retryAfterTime(next.Format(http.TimeFormat), now); !got.Equal(next) {
		t.Fatalf("Retry-After con fecha: %v, se esperaba %v", got, next)
	}
	if got := retryAfterTime("999999999999999999999999999999", now); !got.After(next) {
		t.Fatalf("Retry-After grande desbordó: %v", got)
	}
}

func fullPortalFicha(ruc string) string {
	var main strings.Builder
	main.WriteString(`<div class="list-group-item"><div><h4>Número de RUC:</h4></div><div><h4>`)
	main.WriteString(ruc)
	main.WriteString(` - EMPRESA DE PRUEBA</h4></div></div>`)
	main.WriteString(testFichaFields)
	main.WriteString(`<div class="list-group-item">
		<h4>Fecha de Inscripción:</h4><p>29/05/2023</p>
		<h4>Fecha de Inicio de Actividades:</h4><p>09/06/2023</p></div>
		<div class="list-group-item">
		<h4>Actividad(es) Económica(s):</h4><table><tr><td>Principal</td><td>Ejemplo</td></tr></table>
		<h4>Sistema de Emisión:</h4><h4>MANUAL</h4></div>`)
	main.WriteString(`<form action="/detalles" method="post"><input type="hidden" name="token" value="actualizado">`)
	for _, section := range sunatSections[1:] {
		main.WriteString(`<button name="accion" value="`)
		main.WriteString(section.action)
		main.WriteString(`">Consultar</button>`)
	}
	main.WriteString("</form>")
	return main.String()
}

func TestSUNATFullLookup(t *testing.T) {
	var calls []string
	const search = `<form action="/consulta" method="post">
		<input type="hidden" name="token" value="emitido"><input type="text" name="search1">
		<input type="radio" name="rbtnTipo" value="2"><input type="radio" name="rbtnTipo" value="1" checked>
		<select name="tipdoc"><option disabled value="otro">Otro</option><option value="1">DNI</option></select>
		<input name="search2"><input name="excluido" disabled><input type="submit" name="enviar">
		</form>`
	transport := retryTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			calls = append(calls, "inicio")
			res := retryResponse(req, 200, search)
			res.Header.Set("Set-Cookie", "sid=consulta; Path=/")
			return res, nil
		}
		if err := req.ParseForm(); err != nil {
			t.Fatal(err)
		}
		action := req.PostForm.Get("accion")
		calls = append(calls, action)
		sid, err := req.Cookie("sid")
		if err != nil || sid.Value != "consulta" || req.Header.Get("Origin") != "https://example.test" ||
			req.PostForm.Get("nroRuc") != testRUC {
			t.Fatal("sesión, origen o RUC incorrectos")
		}
		if action == "consPorRuc" {
			v := req.PostForm
			if req.URL.Path != "/consulta" || v.Get("search1") != testRUC || v.Get("token") != "emitido" ||
				!slices.Equal(v["rbtnTipo"], []string{"1"}) || v.Get("tipdoc") != "1" ||
				!v.Has("search2") || v.Has("excluido") || v.Has("enviar") {
				t.Fatalf("controles incorrectos: %v", v)
			}
			return retryResponse(req, 200, fullPortalFicha(testRUC)), nil
		}
		if req.URL.Path != "/detalles" || req.PostForm.Get("token") != "actualizado" || req.PostForm.Get("desRuc") != "EMPRESA DE PRUEBA" {
			t.Fatalf("formulario de detalle incorrecto: %v", req.PostForm)
		}
		return retryResponse(req, 200, validSectionPage(action)), nil
	})
	result := sunatOnline("https://example.test/inicio", transport, 0)(t.Context(), testRUC)
	want := []string{"inicio", "consPorRuc"}
	for _, section := range sunatSections[1:] {
		want = append(want, section.action)
	}
	if !slices.Equal(calls, want) || (cacheEntry{Sections: result.sections}).captureTime(testRUC, time.Now()).IsZero() {
		t.Fatalf("captura incompleta en %v: %+v", calls, result.sections)
	}
	data := result.sections["ficha"].Data.(map[string]any)
	rows, _ := data["actividad_es_economica_s"].([]string)
	if data["fecha_de_inscripcion"] != "29/05/2023" || data["fecha_de_inicio_de_actividades"] != "09/06/2023" ||
		data["sistema_de_emision"] != "MANUAL" || !slices.Equal(rows, []string{"Principal Ejemplo"}) {
		t.Fatalf("campos de la ficha: %+v", data)
	}
}

func TestSUNATRejectsInvalidFicha(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		absent     bool
	}{
		{"error de aplicación", "<title>Página de error</title><p>No se encontraron resultados</p>", false},
		{"RUC distinto", "<div class='list-group-item'><h4>Número de RUC:</h4><h4>20100000001 - OTRA EMPRESA</h4></div><p>No se encontraron resultados</p>", false},
		{"ficha truncada", "<div class='list-group-item'><h4>Número de RUC:</h4><h4>" + testRUC + " - EMPRESA</h4></div><p>No se encontraron resultados</p>", false},
		{"ausencia explícita", "<p>El número de RUC consultado no existe.</p>", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := retryTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return retryResponse(req, 200, retryForm), nil
				}
				return retryResponse(req, 200, tc.body), nil
			})
			got := sunatOnline("https://example.test/inicio", transport, 0)(t.Context(), testRUC)
			if len(got.sections) != 0 || got.absent != tc.absent {
				t.Fatalf("resultado del portal: %+v", got)
			}
		})
	}
}

func TestSUNATRejectsDetailForAnotherRUC(t *testing.T) {
	transport := retryTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return retryResponse(req, 200, retryForm), nil
		}
		action := req.FormValue("accion")
		if action == "consPorRuc" {
			return retryResponse(req, 200, retryFicha), nil
		}
		return retryResponse(req, 200, "<h4>RUC: 20100000001</h4>"+validSectionPage(action)), nil
	})
	got := sunatOnline("https://example.test/inicio", transport, 0)(t.Context(), testRUC)
	if got.sections["ficha"].Status != "disponible" || got.sections["trabajadores"].Status != "" || got.sections["representantes_legales"].Status != "" {
		t.Fatalf("se admitió una respuesta de otro contribuyente: %+v", got.sections)
	}
}
