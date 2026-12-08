package main

import (
	"errors"
	"fmt"
	"runtime"

	"github.com/davidmdm/conf"
	"github.com/davidmdm/x/xerr"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/api/validation"

	"github.com/nestoca/joy-operator/cmd/operator/argocd"
)

type Config struct {
	CatalogName                     string
	ChartCacheDir                   string
	EnvDestinations                 map[string]argocd.ApplicationDestination
	EnvSourcePattern                string
	Concurrency                     int
	Pull                            bool
	ServiceName                     string
	Streams                         []string
	ServiceNamespace                string
	ApplicationRevisionHistoryLimit int
	Labels                          map[string]string
}

var defaultConcurrency = max(4, runtime.GOMAXPROCS(-1))

func GetConfig() (Config, error) {
	cfg := Config{Labels: map[string]string{}}

	conf.Environ.Var(&cfg.EnvDestinations, "ENV_DESTINATIONS", conf.JSON[map[string]argocd.ApplicationDestination])
	conf.Environ.Var(&cfg.EnvSourcePattern, "ENV_SOURCE_PATTERN", conf.Default("environments/*/env.yaml"))
	conf.Environ.Var(&cfg.ChartCacheDir, "CHART_CACHE_DIR", conf.RequiredNonEmpty[string]())
	conf.Environ.Var(&cfg.Concurrency, "CONCURRENCY", conf.Default(defaultConcurrency))
	conf.Environ.Var(&cfg.Pull, "PULL_MODE")
	conf.Environ.Var(&cfg.CatalogName, "DEFAULT_CATALOG", conf.Default("catalog"))
	conf.Environ.Var(&cfg.Streams, "STREAMS")
	conf.Environ.Var(&cfg.ServiceName, "SERVICE_NAME", conf.Default("joy-operator-dev"))
	conf.Environ.Var(&cfg.ServiceNamespace, "SERVICE_NAMESPACE", conf.RequiredNonEmpty[string]())
	conf.Environ.Var(&cfg.ApplicationRevisionHistoryLimit, "APPLICATION_REVISION_HISTORY_LIMIT", conf.Default(3))
	conf.Environ.Var(&cfg.Labels, "OVERLAY_LABELS", conf.WithUnmarshaller[map[string]string](yaml.Unmarshal))

	if err := conf.Environ.Parse(); err != nil {
		return cfg, fmt.Errorf("failed to parse environment: %w", err)
	}

	errs := make([]error, 0, len(cfg.Labels))
	for label := range cfg.Labels {
		if err := msgsAsErr(validation.NameIsDNSSubdomain(label, false)); err != nil {
			errs = append(errs, fmt.Errorf("invalid label %q: %v", label, err))
		}
	}
	if err := xerr.Join(errs...); err != nil {
		return cfg, fmt.Errorf("invalid overlay labels: %w", err)
	}

	return cfg, nil
}

func msgsAsErr(msgs []string) error {
	if len(msgs) == 0 {
		return nil
	}
	errs := make([]error, len(msgs))
	for i, msg := range msgs {
		errs[i] = errors.New(msg)
	}
	return xerr.Join(errs...)
}
