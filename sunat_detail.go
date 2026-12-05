package main

import (
	"slices"
	"strings"

	"golang.org/x/net/html"
)

// Each group identifies one required table by words in its column headings.
var detailTables = map[string][][]string{
	"getinfHis":   {{"nombre|razon_social", "fecha"}, {"condicion", "fecha|desde"}, {"direccion|domicilio", "fecha"}},
	"getCantTrab": {{"periodo", "trabajador"}},
	"getLocAnex":  {{"codigo", "direccion"}},
	"getInfoDC":   {{"monto", "periodo|tributo|fecha"}},
	"getActPro":   {{"acta", "fecha", "infraccion"}},
	"getInfoOT":   {{"periodo", "tributo|omiso|formulario"}},
	"getActCPF":   {{"autoriz", "serie"}, {"orden", "serie"}},
	"getRepLeg":   {{"document", "nombre|apellidos", "cargo"}},
}

func parseSunatDetail(page *html.Node, action string) (string, []table) {
	if portalErrorPage(page) {
		return "", nil
	}
	scope, heading := detailScope(page, action)
	if scope == nil {
		return "", nil
	}
	switch action {
	case "getReactivaPeru", "getPGarantiaCOVID19":
		if heading != nil && detailEmpty(detailMessage(scope, heading)) {
			return "sin_datos", []table{}
		}
		return debtProgram(scope)
	case "getInfoDC", "getInfoOT":
		negative := "no_se_ha_remitido_deuda_en_cobranza_coactiva_que_corresponda_al_contribuyente_consultado"
		if action == "getInfoOT" {
			negative = "no_se_ha_remitido_periodos_omisos_en_los_ultimos_5_anos_a_la_presentacion_que_correspondan_al_contribuyente_consultado"
		}
		message := detailMessage(scope, heading)
		if fieldKey(message) == negative {
			return "disponible", []table{{Columns: []string{"Mensaje"}, Rows: [][]string{{message}}}}
		}
	}
	groups := detailTables[action]
	tables := make([]table, len(groups))
	observed, hasData := 0, false
	for _, elem := range elements(scope, "table") {
		if len(elements(elem, "table")) > 0 || outsideDetail(elem) {
			continue // Layout table; its inner data tables are visited separately.
		}
		group, data, populated := readDetailTable(elem, groups)
		if group < 0 || len(data.Rows) == 0 || tables[group].Columns != nil {
			return "", nil
		}
		tables[group] = data
		observed++
		hasData = hasData || populated
	}
	if observed == 0 {
		if heading != nil && detailEmpty(detailMessage(scope, heading)) {
			return "sin_datos", []table{}
		}
		return "", nil
	}
	if observed != len(groups) {
		return "", nil
	}
	if !hasData {
		return "sin_datos", []table{}
	}
	return "disponible", tables
}

func detailScope(page *html.Node, action string) (*html.Node, *html.Node) {
	var title *html.Node
	for _, section := range sunatSections[1:] {
		if section.action != action {
			continue
		}
		for _, heading := range elements(page, "h1", "h2", "h3", "h4", "h5", "caption", "title", "legend", "b", "strong") {
			key := fieldKey(nodeText(heading))
			if !(strings.Contains(key, section.heading) ||
				(action == "getActCPF" && strings.Contains(key, "facturas_fisicas")) ||
				(action == "getInfoOT" && strings.Contains(key, "omisiones_tributarias"))) || outsideDetail(heading) {
				continue
			}
			if action == "getinfHis" && (strings.Contains(key, "domicilio") || strings.Contains(key, "condicion") || strings.Contains(key, "razon_social")) {
				continue // A single historical subsection does not identify the whole page.
			}
			if action == "getActCPF" && (strings.Contains(key, "autorizad") || strings.Contains(key, "baja")) {
				continue
			}
			if heading.Data == "title" {
				title = page
				continue
			}
			for parent := heading.Parent; parent != nil; parent = parent.Parent {
				if parent.Data == "section" || parent.Data == "main" || parent.Data == "body" || parent.Data == "article" || slices.Contains(strings.Fields(attr(parent, "class")), "panel") {
					return parent, heading
				}
			}
		}
	}
	return title, nil
}

func outsideDetail(node *html.Node) bool {
	for parent := node; parent != nil; parent = parent.Parent {
		switch parent.Data {
		case "nav", "aside", "footer", "a", "button", "script", "style", "template", "noscript":
			return true
		case "head":
			if node.Data != "title" {
				return true
			}
		}
		if hasAttr(parent, "hidden") || attr(parent, "aria-hidden") == "true" {
			return true
		}
	}
	return false
}

// A bare absence message only certifies the panel when it is its entire answer.
func detailMessage(scope, heading *html.Node) string {
	var words []string
	for node := range scope.Descendants() {
		if node.Type == html.ElementNode && (node.Data == "section" || slices.Contains(strings.Fields(attr(node, "class")), "panel")) && !outsideDetail(node) {
			return ""
		}
		if node.Type != html.TextNode || outsideDetail(node) {
			continue
		}
		insideHeading := false
		for parent := node.Parent; parent != nil; parent = parent.Parent {
			if parent == heading {
				insideHeading = true
				break
			}
		}
		if !insideHeading {
			words = append(words, strings.Fields(node.Data)...)
		}
	}
	// The caller already checked every labeled RUC against the requested identity.
	return strings.TrimSpace(labeledRUC.ReplaceAllString(strings.Join(words, " "), ""))
}

func detailEmpty(text string) bool {
	switch fieldKey(text) {
	case "sin_registros", "no_se_encontraron_registros", "no_se_encontraron_resultados",
		"no_hay_informacion", "no_existe_informacion":
		return true
	}
	return false
}

func headerGroup(cells []string, groups [][]string) int {
	if len(cells) < 2 {
		return -1
	}
	headings := fieldKey(strings.Join(cells, " "))
	for i, terms := range groups {
		matched := true
		for _, term := range terms {
			if !slices.ContainsFunc(strings.Split(term, "|"), func(word string) bool { return strings.Contains(headings, word) }) {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

func readDetailTable(elem *html.Node, groups [][]string) (int, table, bool) {
	group := -1
	var data table
	hasData, empty := false, false
	for _, row := range elements(elem, "tr") {
		var cells []string
		for cell := row.FirstChild; cell != nil; cell = cell.NextSibling {
			if cell.Type == html.ElementNode && (cell.Data == "td" || cell.Data == "th") {
				cells = append(cells, nodeText(cell))
			}
		}
		if group < 0 {
			if group = headerGroup(cells, groups); group >= 0 {
				data.Columns = cells
			}
			continue
		}
		if len(cells) > 0 && detailEmpty(cells[0]) && strings.Trim(strings.Join(cells[1:], ""), "- ") == "" {
			if hasData || empty || len(cells) > len(data.Columns) {
				return -1, table{}, false
			}
			empty = true
			cells = append(cells, make([]string, len(data.Columns)-len(cells))...)
		} else {
			if empty || len(cells) != len(data.Columns) || fieldKey(strings.Join(cells, " ")) == "" || len(elements(row, "th")) > 0 {
				return -1, table{}, false
			}
			hasData = true
		}
		data.Rows = append(data.Rows, cells)
	}
	return group, data, hasData
}

func debtProgram(page *html.Node) (string, []table) {
	var messages []string
	for _, item := range elements(page, "h5") {
		if !outsideDetail(item) {
			messages = append(messages, nodeText(item))
		}
	}
	message := strings.Join(messages, " | ")
	if !strings.Contains(fieldKey(message), "deuda_en_cobranza_coactiva_mayor_a_una_1_uit") {
		return "", nil
	}
	var answer string
	for _, badge := range elements(page, "span") {
		if outsideDetail(badge) {
			continue
		}
		classes := strings.Fields(attr(badge, "class"))
		if !slices.Contains(classes, "label-success") && !slices.Contains(classes, "label-danger") {
			continue
		}
		value := fieldKey(nodeText(badge))
		if (value != "si" && value != "no") || answer != "" {
			return "", nil
		}
		answer = nodeText(badge)
	}
	if answer == "" {
		return "", nil
	}
	return "disponible", []table{{Columns: []string{"Tiene deuda mayor a 1 UIT", "Detalle"}, Rows: [][]string{{answer, message}}}}
}
