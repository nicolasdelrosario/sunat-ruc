package main

import (
	"strings"
	"testing"

	"golang.org/x/net/html"
)

func detailTestTable(header, row string) string {
	return "<table><thead><tr><th>" + strings.ReplaceAll(header, "|", "</th><th>") +
		"</th></tr></thead><tbody><tr><td>" + strings.ReplaceAll(row, "|", "</td><td>") + "</td></tr></tbody></table>"
}

func validSectionPage(action string) string {
	switch action {
	case "getinfHis":
		return "<h3>Información histórica</h3>" +
			detailTestTable("Nombre o razón social|Fecha de baja", "No hay Información|-") +
			detailTestTable("Condición del contribuyente|Desde|Hasta", "-|-|01/03/2024") +
			detailTestTable("Dirección del domicilio fiscal|Fecha de baja", "No hay Información|-")
	case "getCantTrab":
		return "<h3>Cantidad de trabajadores</h3>" + detailTestTable("Período|Trabajadores|Pensionistas|Prestadores", "2025-01|2|0|1")
	case "getLocAnex":
		return "<h3>Establecimientos anexos</h3>" + detailTestTable("Código|Tipo|Dirección", "0001|ALMACÉN|AV. EJEMPLO 10")
	case "getInfoDC":
		return "<h3>Deuda en cobranza coactiva</h3><div class='list-group-item'>No se ha remitido deuda en cobranza coactiva que corresponda al contribuyente consultado.</div>"
	case "getActPro":
		return "<h3>Actas probatorias</h3><p>Sin registros</p>"
	case "getInfoOT":
		return "<h3>Información de otros tributos</h3><div class='list-group-item'>No se ha remitido períodos omisos en los últimos 5 años a la presentación que correspondan al contribuyente consultado.</div>"
	case "getActCPF":
		return "<h3>Facturas físicas</h3>" +
			detailTestTable("Número de autorización|Comprobante|Serie", "001|FACTURA|F001") +
			detailTestTable("Número de orden|Comprobante|Serie", "No hay Información")
	case "getRepLeg":
		return "<h3>Representantes legales</h3>" + detailTestTable("Documento|Número|Nombre|Cargo|Desde", "DNI|00000000|EJEMPLO|GERENTE|01/03/2024")
	case "getReactivaPeru":
		return "<h3>Reactiva Perú</h3><h5>¿Tiene deuda en cobranza coactiva mayor a una (1) UIT?</h5><h5><span class='label label-success'>NO</span></h5>"
	case "getPGarantiaCOVID19":
		return "<h3>Programa de Garantías COVID-19</h3><h5>¿Tiene deuda en cobranza coactiva mayor a una (1) UIT?</h5><h5><span class='label label-danger'>SÍ</span></h5>"
	}
	return ""
}

func TestSUNATSectionFormat(t *testing.T) {
	for _, section := range sunatSections[1:] {
		t.Run(section.key, func(t *testing.T) {
			doc, err := html.Parse(strings.NewReader(validSectionPage(section.action)))
			if err != nil {
				t.Fatal(err)
			}
			status, tables := parseSunatDetail(doc, section.action)
			if section.action == "getActPro" {
				if status != "sin_datos" || len(tables) != 0 {
					t.Fatalf("ausencia explícita: %s, %+v", status, tables)
				}
				return
			}
			if status != "disponible" || len(tables) == 0 || len(tables[0].Rows) == 0 {
				t.Fatalf("detalle: %s, %+v", status, tables)
			}
			if section.action == "getinfHis" && len(tables) != 3 || section.action == "getActCPF" && len(tables) != 2 {
				t.Fatalf("faltan bloques en %+v", tables)
			}
			if section.action == "getReactivaPeru" && tables[0].Rows[0][0] != "NO" {
				t.Fatalf("se perdió la respuesta: %+v", tables)
			}
		})
	}
}

func TestSUNATIncompleteSections(t *testing.T) {
	for _, tc := range []struct{ action, page string }{
		{"getCantTrab", "<h3>Trabajadores</h3><table><tr><th>Período</th><th>Trabajadores</th></tr></table>"},
		{"getCantTrab", "<h3>Trabajadores</h3>" + detailTestTable("Código|Descripción", "Texto|Otro") + "<p>Sin registros</p>"},
		{"getCantTrab", "<h3>Trabajadores</h3>" + detailTestTable("Período|Trabajadores", "2025-01")},
		{"getinfHis", "<h3>Información histórica</h3>" + detailTestTable("Condición|Fecha desde", "HABIDO|01/03/2024")},
		{"getActCPF", "<h3>Facturas físicas</h3>" + detailTestTable("Autorización|Serie", "No hay Información")},
		{"getRepLeg", validSectionPage("getActPro")},
		{"getRepLeg", "<nav><h3>Representantes legales</h3></nav><section><h3>Datos de contacto</h3><p>Sin registros</p></section>"},
		{"getRepLeg", "<h3>Representantes legales</h3><section><p>Sin registros</p></section>"},
		{"getRepLeg", "<section><h3>Representantes legales</h3><p>Datos pendientes</p><p>Sin registros</p></section>"},
		{"getinfHis", "<h3>Histórico de domicilio fiscal</h3><p>Sin registros</p>"},
		{"getActCPF", "<h3>Facturas físicas</h3><h4>Facturas autorizadas</h4><p>Sin registros</p>"},
		{"getInfoDC", "<title>Página de error</title><h3>Deuda coactiva</h3><p>Sin registros</p>"},
		{"getReactivaPeru", "<h3>Reactiva Perú</h3><span class='label label-danger'>NO</span>"},
		{"getPGarantiaCOVID19", "<h3>Garantías COVID-19</h3><h5>¿Tiene deuda en cobranza coactiva mayor a una (1) UIT?</h5>"},
	} {
		doc, err := html.Parse(strings.NewReader(tc.page))
		if err != nil {
			t.Fatal(err)
		}
		if status, rows := parseSunatDetail(doc, tc.action); status != "" || rows != nil {
			t.Errorf("se aceptó una página incompleta para %s: %s, %+v", tc.action, status, rows)
		}
	}
}

func TestSUNATDetailWithIdentityLine(t *testing.T) {
	for _, tc := range []struct{ action, body, status string }{
		{"getInfoDC", "<h3>Deuda en cobranza coactiva</h3><div class='list-group-item'>No se ha remitido deuda en cobranza coactiva que corresponda al contribuyente consultado.</div>", "disponible"},
		{"getRepLeg", "<h3>Representantes legales</h3><p>Sin registros</p>", "sin_datos"},
		{"getReactivaPeru", "<h3>Reactiva Perú</h3><p>Sin registros</p>", "sin_datos"},
	} {
		doc, err := html.Parse(strings.NewReader("<main><p>RUC: 20611062169</p>" + tc.body + "</main>"))
		if err != nil {
			t.Fatal(err)
		}
		if status, _ := parseSunatDetail(doc, tc.action); status != tc.status {
			t.Errorf("%s: estado %q, se esperaba %q", tc.action, status, tc.status)
		}
	}
}
