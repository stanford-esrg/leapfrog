package modules

import "testing"

// "Přijmout" in windows-1250, where ř is 0xF8 (ø in windows-1252).
const cp1250Script = "var label = \"P\xf8ijmout\";"

func TestFetchedScriptsAreDecodedByTheirCharset(t *testing.T) {
	meta := PageMetadata{Body: []byte(cp1250Script), ContentType: "application/javascript; charset=windows-1250"}
	if got := fetchedScriptText(meta); got != `var label = "Přijmout";` {
		t.Errorf("labelled windows-1250: %q", got)
	}
	meta.ContentType = "text/javascript"
	if got := fetchedScriptText(meta); got != `var label = "Pøijmout";` {
		t.Errorf("unlabelled is windows-1252: %q", got)
	}
	meta.Body = []byte(`var label = "Přijmout";`)
	meta.ContentType = "application/javascript; charset=iso-8859-1"
	if got := fetchedScriptText(meta); got != `var label = "Přijmout";` {
		t.Errorf("UTF-8 bytes must be left alone whatever the label: %q", got)
	}
}

func TestInlineScriptsCarryThePagesCharset(t *testing.T) {
	page := "<html><head><meta charset=\"windows-1250\"></head><body><script>" + cp1250Script + "</script></body></html>"
	scripts := ExtractScriptsFromHTML("https://example.com/", page)
	if len(scripts) != 1 || scripts[0].Charset != "windows-1250" {
		t.Fatalf("expected one inline script in windows-1250, got %+v", scripts)
	}
	utf8Page := `<html><body><script>var label = "Přijmout";</script></body></html>`
	if scripts := ExtractScriptsFromHTML("https://example.com/", utf8Page); len(scripts) != 1 || scripts[0].Charset != "" {
		t.Fatalf("a UTF-8 page needs no charset, got %+v", scripts)
	}
}
