package fleet

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Repository is one repository of an organization.
type Repository struct {
	Name       string `json:"full_name"`
	Visibility string `json:"visibility"`
	Archived   bool   `json:"archived"`
}

// Repositories lists an organization's repositories that the credential can see.
func (g *GitHub) Repositories(ctx context.Context, org string) ([]Repository, error) {
	if !ValidScope("orgs/" + org) {
		return nil, fmt.Errorf("invalid organization")
	}
	out := []Repository{}
	for page := 1; page <= 10; page++ {
		var list []Repository
		if err := g.get(ctx, fmt.Sprintf("/orgs/%s/repos?type=all&sort=full_name&per_page=100&page=%d", org, page), &list); err != nil {
			return nil, err
		}
		for _, r := range list {
			if !ValidScope("repos/"+r.Name) || r.Visibility == "" {
				return nil, fmt.Errorf("GitHub returned an unreadable repository list")
			}
			out = append(out, r)
		}
		if len(list) < 100 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("more than 1000 repositories")
}

const (
	repositoriesEvery = 5 * time.Minute // between two readings of the list
	repositoriesRetry = time.Minute     // after a failure
)

// RepositoryList keeps an organization's repositories up to date. When GitHub
// does not answer, the last known list stays in use.
type RepositoryList struct {
	Org  string
	Read func(ctx context.Context, org string) ([]Repository, error)

	mu    sync.Mutex
	next  time.Time
	kinds map[string]string // lower case name -> visibility
	names []string          // private ones in use, sorted
	other []string          // the rest in use, sorted
	err   error             // of the last reading
}

// Refresh reads the list when it is due and returns the last reading's error.
func (l *RepositoryList) Refresh(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().Before(l.next) {
		return l.err
	}
	list, err := l.Read(ctx, l.Org)
	if l.err = err; err != nil {
		l.next = time.Now().Add(repositoriesRetry)
		return err
	}
	l.next = time.Now().Add(repositoriesEvery)
	l.kinds, l.names, l.other = map[string]string{}, nil, nil
	for _, r := range list {
		l.kinds[strings.ToLower(r.Name)] = r.Visibility
		switch {
		case r.Archived:
		case r.Visibility == "private":
			l.names = append(l.names, r.Name)
		default:
			l.other = append(l.other, r.Name)
		}
	}
	sort.Strings(l.names)
	sort.Strings(l.other)
	return nil
}

// With returns the given repositories and every private one that is not archived.
func (l *RepositoryList) With(repos []string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out, seen := []string{}, map[string]bool{}
	for _, r := range append(append([]string{}, repos...), l.names...) {
		if key := strings.ToLower(r); !seen[key] {
			seen[key] = true
			out = append(out, r)
		}
	}
	return out
}

// Without returns the repositories in use that With leaves out.
func (l *RepositoryList) Without(repos []string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.other), func(name string) bool {
		return slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(r, name) })
	})
}

// Known says whether the list was ever read.
func (l *RepositoryList) Known() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.kinds != nil
}

// Private says whether a repository is known to be private.
func (l *RepositoryList) Private(repo string) bool { return l.kind(repo) == "private" }

// Public says whether a repository is known to be public.
func (l *RepositoryList) Public(repo string) bool { return l.kind(repo) == "public" }

func (l *RepositoryList) kind(repo string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.kinds[strings.ToLower(repo)]
}
