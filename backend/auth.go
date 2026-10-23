package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type identity struct {
	User   string   `json:"user"`
	Groups []string `json:"groups"`
}

// perm is a Kubernetes permission checked with a SubjectAccessReview when
// OIDC is enabled. The three of them mirror what Veeam Kasten itself requires.
type perm struct{ verb, group, resource string }

var (
	permList    = perm{"list", "apps.kio.kasten.io", "restorepoints"}
	permBrowse  = perm{"create", "datamover.kio.kasten.io", "filerecoverysessions"}
	permRestore = perm{"create", "actions.kio.kasten.io", "restoreactions"}
)

type ctxKey struct{}

// identityFrom reads the user set by the oauth2-proxy sidecar. Behind it the
// app only listens on localhost, so these headers cannot be forged.
func (s *server) identityFrom(r *http.Request) (identity, bool) {
	if s.cfg.authMode != "oidc" {
		return identity{User: "anonymous"}, true
	}
	user := strings.TrimSpace(r.Header.Get(s.cfg.userHeader))
	if user == "" {
		return identity{}, false
	}
	id := identity{User: s.cfg.userPrefix + user}
	for _, v := range r.Header.Values(s.cfg.groupsHeader) {
		for _, g := range strings.Split(v, ",") {
			if g = strings.TrimSpace(g); g != "" {
				id.Groups = append(id.Groups, s.cfg.groupsPrefix+g)
			}
		}
	}
	return id, true
}

func identityOf(ctx context.Context) identity {
	id, _ := ctx.Value(ctxKey{}).(identity)
	return id
}

func (s *server) namespaceAllowed(ns string) bool {
	if ns == "" || ns == s.cfg.kastenNamespace {
		return false
	}
	if s.cfg.nsInclude != nil && !s.cfg.nsInclude.MatchString(ns) {
		return false
	}
	return s.cfg.nsExclude == nil || !s.cfg.nsExclude.MatchString(ns)
}

// can tells whether the caller may perform p in ns. Without OIDC only the
// namespace filter applies.
func (s *server) can(ctx context.Context, ns string, p perm) (bool, error) {
	if !s.namespaceAllowed(ns) {
		return false, nil
	}
	if s.cfg.authMode != "oidc" {
		return true, nil
	}
	id := identityOf(ctx)
	key := strings.Join([]string{id.User, strings.Join(id.Groups, ","), ns, p.verb, p.group, p.resource}, "|")
	if allowed, ok := s.sar.get(key); ok {
		return allowed, nil
	}
	review := &authv1.SubjectAccessReview{Spec: authv1.SubjectAccessReviewSpec{
		User:   id.User,
		Groups: id.Groups,
		ResourceAttributes: &authv1.ResourceAttributes{
			Namespace: ns, Verb: p.verb, Group: p.group, Resource: p.resource,
		},
	}}
	res, err := s.cs.AuthorizationV1().SubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	s.sar.put(key, res.Status.Allowed)
	return res.Status.Allowed, nil
}

type sarEntry struct {
	allowed bool
	until   time.Time
}

type sarCache struct {
	mu sync.Mutex
	m  map[string]sarEntry
}

func newSARCache() *sarCache { return &sarCache{m: map[string]sarEntry{}} }

func (c *sarCache) get(key string) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || time.Now().After(e.until) {
		return false, false
	}
	return e.allowed, true
}

func (c *sarCache) put(key string, allowed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > 5000 {
		c.m = map[string]sarEntry{}
	}
	c.m[key] = sarEntry{allowed: allowed, until: time.Now().Add(30 * time.Second)}
}
