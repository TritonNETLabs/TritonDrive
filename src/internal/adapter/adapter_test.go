package adapter

import "testing"

func TestGrantPath(t *testing.T) {
	g := Grant{Share: "s", Root: "/media/films"}
	for in, want := range map[string]string{
		"":                "/media/films",
		"/":               "/media/films",
		"a/b":             "/media/films/a/b",
		"/a/../b":         "/media/films/b",
		"../../etc":       "/media/films/etc",
		"/../../../x/./y": "/media/films/x/y",
	} {
		if got := g.Path(in); got != want {
			t.Errorf("Path(%q) = %q, want %q", in, got, want)
		}
	}
	if got := (Grant{Root: "/"}).Path("x"); got != "/x" {
		t.Errorf("root grant: %q", got)
	}
	if got := (Grant{}).Path("x"); got != "/x" {
		t.Errorf("empty root: %q", got)
	}
	for p, want := range map[string]bool{"": true, "/": true, "/..": true, "a": false, "a/..": true} {
		if g.IsRoot(p) != want {
			t.Errorf("IsRoot(%q) != %v", p, want)
		}
	}
	gs := []Grant{{Share: "a"}, {Share: "b", Writable: true}}
	if g, ok := Find(gs, "b"); !ok || !g.Writable {
		t.Fatal("Find b")
	}
	if _, ok := Find(gs, "c"); ok {
		t.Fatal("found c")
	}
}
