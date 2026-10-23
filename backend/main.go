package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var version = "dev"

type config struct {
	listenAddr      string
	staticDir       string
	clusterName     string
	kastenNamespace string
	// Label value put on every object this instance creates, so that several
	// installs never clean up each other's sessions.
	instance    string
	helperImage string

	authMode     string // none | oidc
	userHeader   string
	userPrefix   string
	groupsHeader string
	groupsPrefix string

	nsInclude *regexp.Regexp
	nsExclude *regexp.Regexp

	// Restore methods, each one needs extra RBAC that the chart only grants
	// when it is enabled. With both off the UI is download only.
	execEnabled   bool
	helperEnabled bool
}

type server struct {
	cfg      config
	rest     *rest.Config
	cs       kubernetes.Interface
	dyn      dynamic.Interface
	sessions *sessionStore
	sar      *sarCache
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func optionalRegexp(key, def string) *regexp.Regexp {
	v := strings.TrimSpace(env(key, def))
	if v == "" {
		return nil
	}
	re, err := regexp.Compile(v)
	if err != nil {
		log.Fatalf("%s: invalid regular expression: %v", key, err)
	}
	return re
}

func loadConfig() config {
	cfg := config{
		listenAddr:      env("LISTEN_ADDR", ":8080"),
		staticDir:       env("STATIC_DIR", "../frontend"),
		clusterName:     env("CLUSTER_NAME", ""),
		kastenNamespace: env("KASTEN_NAMESPACE", "kasten-io"),
		instance:        env("INSTANCE", env("POD_NAMESPACE", "local")),
		helperImage:     env("HELPER_IMAGE", "docker.io/cpouthier/kasten-file-recovery-ui:"+version),
		authMode:        env("AUTH_MODE", "none"),
		userHeader:      env("OIDC_USERNAME_HEADER", "X-Forwarded-Email"),
		userPrefix:      env("OIDC_USERNAME_PREFIX", ""),
		groupsHeader:    env("OIDC_GROUPS_HEADER", "X-Forwarded-Groups"),
		groupsPrefix:    env("OIDC_GROUPS_PREFIX", ""),
		nsInclude:       optionalRegexp("NAMESPACE_INCLUDE", ""),
		nsExclude:       optionalRegexp("NAMESPACE_EXCLUDE", "^(kube-.*|kasten-io)$"),
		execEnabled:     env("RESTORE_EXEC_ENABLED", "true") == "true",
		helperEnabled:   env("RESTORE_HELPER_ENABLED", "true") == "true",
	}
	if cfg.authMode != "none" && cfg.authMode != "oidc" {
		log.Fatalf("AUTH_MODE must be none or oidc, got %q", cfg.authMode)
	}
	return cfg
}

// kubeConfig uses the in-cluster config, or the local kubeconfig (optionally
// the KUBE_CONTEXT context) when running on a workstation.
func kubeConfig() (*rest.Config, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(),
			&clientcmd.ConfigOverrides{CurrentContext: os.Getenv("KUBE_CONTEXT")},
		).ClientConfig()
		if err != nil {
			return nil, err
		}
	}
	cfg.QPS, cfg.Burst = 50, 100
	return cfg, nil
}

func main() {
	cfg := loadConfig()
	rc, err := kubeConfig()
	if err != nil {
		log.Fatalf("kubernetes config: %v", err)
	}
	s := &server{
		cfg:      cfg,
		rest:     rc,
		cs:       kubernetes.NewForConfigOrDie(rc),
		dyn:      dynamic.NewForConfigOrDie(rc),
		sessions: newSessionStore(),
		sar:      newSARCache(),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Sessions and helper pods left behind by a previous run are useless (the
	// SSH keys only lived in memory), and a workload may still be scaled down.
	s.cleanupOrphans(ctx)

	srv := &http.Server{Addr: cfg.listenAddr, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		log.Printf("shutting down, closing %d session(s)", s.sessions.count())
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		s.closeAllSessions(sctx)
		_ = srv.Shutdown(sctx)
	}()

	log.Printf("kasten-file-recovery-ui %s listening on %s (auth: %s, instance: %s)", version, cfg.listenAddr, cfg.authMode, cfg.instance)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
