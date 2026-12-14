package main

import (
	"os"
	"strings"
	"testing"
)

func TestSlugOf(t *testing.T) {
	cases := map[string]string{
		"https://example.com/driving": "example-com-driving",
		"https://Example.com/a/b?q=1": "example-com-a-b",
		"saved_page.html":             "saved-page",
		"/tmp/reports/Home Page.html": "home-page",
		"???":                         "page",
	}
	for in, want := range cases {
		if got := slugOf(in); got != want {
			t.Errorf("slugOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestComma(t *testing.T) {
	cases := map[int]string{
		0:        "0",
		999:      "999",
		1000:     "1,000",
		1234567:  "1,234,567",
		-1234567: "-1,234,567",
	}
	for in, want := range cases {
		if got := comma(in); got != want {
			t.Errorf("comma(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestParseHTML(t *testing.T) {
	src := []byte(`<div class="a"><p>hi<br>there</p><img src="x.png"><!-- c --><script>if (a < b) {}</script></div>`)
	nodes, commentBytes := parseHTML(src)

	tags := make([]string, len(nodes))
	for i, n := range nodes {
		tags[i] = n.Tag
	}
	if got, want := strings.Join(tags, ","), "div,p,br,img,script"; got != want {
		t.Fatalf("tags = %s, want %s", got, want)
	}
	if commentBytes != len("<!-- c -->") {
		t.Errorf("commentBytes = %d, want %d", commentBytes, len("<!-- c -->"))
	}

	div := nodes[0]
	if div.Size() != len(src) {
		t.Errorf("div size = %d, want %d", div.Size(), len(src))
	}
	if got := div.AttrOr("class"); got != "a" {
		t.Errorf(`div class = %q, want "a"`, got)
	}
	if len(div.Children) != 3 {
		t.Errorf("div has %d children, want 3 (p, img, script)", len(div.Children))
	}
}

func TestAnalyseReport(t *testing.T) {
	raw, err := os.ReadFile("testdata/sample.html")
	if err != nil {
		t.Fatal(err)
	}
	report := analyse(raw, -1, "testdata/sample.html", "n/a (local file)",
		options{budgetKB: 1, top: 15, minRepeatBytes: 120})

	for _, want := range []string{
		"# HTML bloat report",
		"## 1. Summary",
		"## 2. Where the bytes live",
		"## 3. Tag breakdown",
		"## 4. Attribute breakdown",
		"## 5. Classes / Tailwind",
		"## 6. Inline SVG",
		"## 7. Repeated markup",
		"## 8. Navigation and links",
		"## 9. Inline scripts, styles and data",
		"## 10. Suggested next steps",
		"Budget (1.0 KB decoded)",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q", want)
		}
	}
}
