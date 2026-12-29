package fleet

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestRepositories(t *testing.T) {
	answer := `[{"full_name":"octo/app","visibility":"private"},{"full_name":"octo/site","visibility":"public"}]`
	g := githubForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/orgs/octo/repos" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.Write([]byte(answer))
	}))
	list, err := g.Repositories(t.Context(), "octo")
	if err != nil || len(list) != 2 || list[1].Visibility != "public" {
		t.Fatal(list, err)
	}
	answer = `[{"full_name":"octo/app"}]`
	if _, err := g.Repositories(t.Context(), "octo"); err == nil {
		t.Fatal("accepted without visibility")
	}
}

func TestRepositoryList(t *testing.T) {
	var answer []Repository
	var fail error
	reads := 0
	l := &RepositoryList{Org: "octo", Read: func(context.Context, string) ([]Repository, error) { reads++; return answer, fail }}
	refresh := func() error { l.next = time.Time{}; return l.Refresh(t.Context()) }

	fail = errors.New("down")
	if refresh() == nil || !reflect.DeepEqual(l.With([]string{"octo/app"}), []string{"octo/app"}) || l.Public("octo/site") {
		t.Fatal("not only the given ones before the first list")
	}
	if l.Refresh(t.Context()) == nil || reads != 1 {
		t.Fatal("the error is not kept, or read again too early")
	}
	fail, answer = nil, []Repository{{"octo/zoo", "private", false}, {"octo/App", "private", false}, {"octo/old", "private", true}, {"octo/site", "public", false}}
	want := []string{"octo/app", "octo/zoo"}
	if err := refresh(); err != nil || !reflect.DeepEqual(l.With([]string{"octo/app"}), want) {
		t.Fatal(l.With([]string{"octo/app"}), err)
	}
	if got := l.Without(nil); !reflect.DeepEqual(got, []string{"octo/site"}) || len(l.Without([]string{"octo/SITE"})) != 0 {
		t.Fatal("not served", got)
	}
	if !l.Private("octo/ZOO") || l.Private("octo/site") || !l.Public("Octo/site") || l.Public("octo/unknown") {
		t.Fatal("wrong kinds")
	}
	fail = errors.New("down")
	if refresh() == nil || !l.Private("octo/zoo") {
		t.Fatal("the last list is lost")
	}
	fail, answer = nil, []Repository{{"octo/zoo", "public", false}}
	if err := refresh(); err != nil || l.Private("octo/zoo") || len(l.With(nil)) != 0 {
		t.Fatal("still private")
	}
}
