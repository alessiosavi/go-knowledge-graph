// Package namecontract holds fixtures for the product names port tests.
package namecontract

type Row struct {
	ID, ProductID, Store, Domain, Title string
}

type Match struct {
	Span     string
	Total    int
	Products []Row
}

type Case struct {
	Name, Question string
	Want           []Match
}

func Catalogue(tag, domain, other string) ([]Row, []Case) {
	first, second, foreign := "a."+tag+".example", "b."+tag+".example", "c."+tag+".example"
	p := func(id, store, domain, title string) Row {
		return Row{ID: store + "/" + id, ProductID: store + ":" + id, Store: store, Domain: domain, Title: title}
	}
	thermo := p("exact", first, domain, "Thérmo-GP")
	short := p("kit", first, domain, "Thermo-GP Kit")
	long := p("long", first, domain, "Thermo-GP Alpha Plus")
	a1 := p("a1", first, domain, "Thermo-GP Àlpha")
	a2 := p("a2", first, domain, "Thermo-GP Alpha")
	b1 := p("a1", second, domain, "Thermo-GP Alpha")
	one := p("one", second, domain, "One-Step")
	belt := p("belt", first, domain, "Cintura in pelle marrone")
	lamp := p("lamp", first, domain, "Lumina Pro")
	article := p("article", first, domain, "La lampada Lumina Pro")
	longest := p("longest", second, domain, "Alpha Beta Gamma Delta Epsilon Zeta")
	overlap := p("overlap", first, domain, "Beta Gamma")
	fifth := p("fifth", first, domain, "Quiet Tray")
	deva := p("deva", first, domain, "कला दीप")
	rows := []Row{
		b1, a2, short, one, a1, lamp, thermo, long, belt, article, longest, overlap, fifth, deva,
		p("single", first, domain, "ColorChange"),
		p("stop-end", first, domain, "Bright for lamps"),
		p("stop-title", first, domain, "Con Lampada"),
		p("foreign", foreign, other, "Thermo-GP"),
		p("foreign-only", foreign, other, "Foreign Only"),
	}
	m := func(span string, products ...Row) Match {
		return Match{Span: span, Total: len(products), Products: products}
	}
	tcs := []Case{
		{"incident and multi-store order", "qual è la differenza tra Thermo-GP e One-Step?", []Match{
			m("thermo gp", thermo, a1, a2, b1, short, long), m("one step", one),
		}},
		{"open need", "Cerco una cintura in pelle", []Match{m("cintura in pelle", belt)}},
		{"stopword at start", "la lampada Lumina Pro", []Match{m("lumina pro", lamp)}},
		{"stopword at end", "Bright for", nil},
		{"title starts with a stopword", "Con Lampada", nil},
		{"Devanagari title", "कला दीप", []Match{m("कला दीप", deva)}},
		{"distinct Devanagari marks", "कली दीप", nil},
		{"single token", "ColorChange", nil},
		{"clause boundary", "Which one? Step by step, how should I choose?", nil},
		{"line boundary", "Which one\u2028Step by step?", nil},
		{"longest match, no overlap", "Alpha Beta Gamma Delta Epsilon Zeta", []Match{m("alpha beta gamma delta epsilon", longest)}},
		{"distinct spans and four-name cap", "Lamp or Lumina Pro, One-Step, Lumina Pro, Quiet Tray, Cintura in pelle, Thermo-GP",
			[]Match{m("lumina pro", lamp), m("one step", one), m("quiet tray", fifth), m("cintura in pelle", belt)}},
		{"other bound domain", "Foreign Only", nil},
		{"empty", " ", nil},
	}
	return rows, tcs
}
