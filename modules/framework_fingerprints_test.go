package modules

import "testing"

func TestFrameworkFingerprints(t *testing.T) {
	cases := []struct {
		name string
		html string
		want []string // every other framework must not be detected
	}{
		{"jquery script", `<script src="/js/jquery.min.js"></script>`, []string{"jquery"}},
		{"jquery inline", `<script>jQuery(function () {})</script>`, []string{"jquery"}},
		{"react server-rendered", `<div id="root" data-reactroot="">x</div>`, []string{"react"}},
		{"next.js", `<script id="__NEXT_DATA__" type="application/json">{}</script>`, []string{"react"}},
		{"angular", `<app-root ng-version="17.0.0"></app-root>`, []string{"angular"}},
		{"angularjs", `<html ng-app="shop">`, []string{"angular"}},
		{"vue scoped styles", `<div data-v-7ba5bd90 class="card">x</div>`, []string{"vue"}},
		{"nuxt", `<script>window.__NUXT__={}</script>`, []string{"vue"}},
		{"wordpress generator", `<meta name="generator" content="WordPress 6.4.2" />`, []string{"wordpress"}},
		{"wordpress core script", `<script src="https://example.com/wp-includes/js/jquery/jquery.min.js"></script>`, []string{"wordpress", "jquery"}},
		{"ordinary words", `<p>Our reaction to the rectangular plan, from our point de vue.</p><a class="loading-app" href="#">x</a>`, nil},
		{"another site's uploads", `<img src="https://blog.example.org/wp-content/uploads/a.jpg">`, nil},
	}
	for _, c := range cases {
		got := map[string]bool{}
		for _, framework := range determineFrameworks([]byte(c.html)) {
			got[framework] = true
		}
		want := map[string]bool{}
		for _, framework := range c.want {
			want[framework] = true
		}
		for framework := range frameworkPossibilities {
			if got[framework] != want[framework] {
				t.Errorf("%s: %s detected = %v, want %v", c.name, framework, got[framework], want[framework])
			}
		}
	}
}
