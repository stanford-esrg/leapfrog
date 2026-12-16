package modules

import "testing"

func TestIsResourceCapturing(t *testing.T) {
	cases := []struct {
		source string
		want   bool
	}{
		{`fetch('/api/data').then(r => r.json())`, true},
		{`var x = new XMLHttpRequest(); x.open('GET', '/x');`, true},
		{`document.location.href = 'https://example.com/x';`, true},
		{`var s = document.createElement('script'); s.src = 'a.js'; document.body.appendChild(s);`, true},
		{`console.log('hello world');`, false},
		{`function add(a, b) { return a + b; }`, false},
		{`var dataLayer = dataLayer || []; dataLayer.push({event: 'pageview'});`, false},
	}

	for _, c := range cases {
		if got := IsResourceCapturing(c.source); got != c.want {
			t.Errorf("IsResourceCapturing(%q) = %v, want %v", c.source, got, c.want)
		}
	}
}
