package bdpmedia

import (
	"net/url"
	"testing"
)

func TestNegotiation(t *testing.T) {
	show := Offers{Media: []string{Markdown, JSON}}
	list := Offers{Media: []string{Markdown, JSON, JSONL, Page}}
	call := Offers{Media: []string{JSON, Markdown, Page}}
	next := Offers{Media: []string{Page, Markdown}, Continuation: true}
	for _, tc := range []struct {
		name, method      string
		offers            Offers
		accept            []string
		query, post, want string
		status            int
	}{
		{"no MIME continuation", "GET", list, []string{"application/json;bdp*0=page"}, "", "", "", 406},
		{"no continued POST mirror", "POST", call, []string{"application/json;bdp*0=page"}, "", "page", "", 400},
		{"literal q exclusion", "GET", show, []string{"application/json;q=0;q*0=1"}, "", "", "", 406},
		{"empty member", "GET", show, []string{"application/json,,text/markdown"}, "", "", Markdown, 200},
		{"entirely empty", "GET", show, []string{""}, "", "", "", 406},
		{"exponent weight", "GET", show, []string{"application/json;q=1e-1"}, "", "", "", 406},
		{"route default", "GET", Offers{Media: []string{JSON, Markdown}, Default: Markdown}, nil, "", "", Markdown, 200},
		{"default ignored with wildcard", "GET", Offers{Media: []string{JSON, Markdown}, Default: Markdown}, []string{"*/*"}, "", "", JSON, 200},
		{"page exact exclusion", "GET", list, []string{Page + ";q=0, */*"}, "", "", Markdown, 200},
		{"exclude json does not exclude explicit page", "GET", list, []string{Page + ", application/json;q=0"}, "", "", Page, 200},
		{"wildcard cannot select page alone", "GET", Offers{Media: []string{Page}}, []string{"*/*"}, "", "", "", 406},
		{"show default", "GET", show, nil, "", "", Markdown, 200},
		{"show tie", "GET", show, []string{JSON, Markdown}, "", "", Markdown, 200},
		{"browser", "GET", list, []string{"text/html, */*;q=0.8"}, "", "", Markdown, 200},
		{"comma in parameter", "GET", list, []string{"text/html;note=\"a,b\", application/json"}, "", "", JSON, 200},
		{"exclude exact", "GET", show, []string{"text/markdown;q=0, */*"}, "", "", JSON, 200},
		{"exclude both", "GET", show, []string{"text/*;q=0, application/json;q=0, */*"}, "", "", "", 406},
		{"duplicate first high", "GET", show, []string{"application/json, application/json;q=0"}, "", "", JSON, 200},
		{"duplicate last high", "GET", show, []string{"application/json;q=0", JSON}, "", "", JSON, 200},
		{"machine page tie", "GET", list, []string{Markdown, Page, JSON}, "", "", Page, 200},
		{"lower page", "GET", list, []string{JSON, Page + ";q=0.5"}, "", "", JSON, 200},
		{"whole json", "GET", list, []string{JSON}, "", "", JSON, 200},
		{"page excluded", "GET", list, []string{JSON, Page + ";q=0"}, "", "", JSON, 200},
		{"wildcard no page", "GET", list, []string{"application/*"}, "", "", JSON, 200},
		{"continuation", "GET", next, []string{"*/*"}, "", "", Page, 200},
		{"continuation override", "GET", next, []string{JSON}, "bdp-format=markdown", "", Markdown, 200},
		{"continuation unavailable", "GET", next, nil, "bdp-format=jsonl", "", "", 406},
		{"get override", "GET", list, []string{Markdown}, "bdp-format=json", "", "application/json", 200},
		{"get repeated", "GET", show, nil, "bdp-format=json&bdp-format=json", "", "", 400},
		{"get empty", "GET", show, nil, "bdp-format=", "", "", 400},
		{"get case sensitive", "GET", show, nil, "bdp-format=JSON", "", "", 406},
		{"call tie", "POST", call, []string{Markdown, JSON}, "", "", JSON, 200},
		{"post override", "POST", call, nil, "bdp-format=json", "json", "", 400},
		{"post conflict", "POST", call, []string{Markdown}, "", "json", "", 400},
		{"post page mirror", "POST", call, []string{JSON}, "", "page", "", 400},
		{"post explicit", "POST", call, []string{Page}, "", "page", Page, 200},
		{"post wildcard empty members", "POST", call, []string{", */*,"}, "", "page", Page, 200},
		{"post wildcard empty field", "POST", call, []string{"", "*/*"}, "", "page", Page, 200},
		{"post empty only", "POST", call, []string{",,"}, "", "page", "", 400},
		{"post weighted wildcard", "POST", call, []string{"*/*;q=1"}, "", "page", "", 400},
		{"post wildcard plus JSON", "POST", call, []string{"*/*", JSON}, "", "page", "", 400},
		{"post wildcard plus extension", "POST", call, []string{"*/*,application/json;bdp*0=page"}, "", "page", "", 400},
		{"post wildcard", "POST", call, []string{"*/*"}, "", "page", Page, 200},
		{"post unavailable", "POST", call, nil, "", "sse", "", 406},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if media, status := tc.offers.Select(tc.method, tc.accept, q, tc.post); media != tc.want || status != tc.status {
				t.Fatalf("got %q %d, want %q %d", media, status, tc.want, tc.status)
			}
		})
	}
}
