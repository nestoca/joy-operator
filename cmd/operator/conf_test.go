package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestConfigParsing(t *testing.T) {
	t.Run("overlays", func(t *testing.T) {
		setEnv(t, map[string]string{
			"CHART_CACHE_DIR":   "/tmp",
			"SERVICE_NAMESPACE": "default",
			"OVERLAY_LABELS":    toYamlString(t, map[string]string{"region": "narnia", "joy.nesto.ca/tier": "fantastic"}),
		})
		cfg, err := GetConfig()
		require.NoError(t, err)
		require.EqualValues(
			t,
			map[string]string{"region": "narnia", "joy.nesto.ca/tier": "fantastic"},
			cfg.Labels,
		)
	})
	t.Run("invalid overlay", func(t *testing.T) {
		setEnv(t, map[string]string{
			"CHART_CACHE_DIR":   "/tmp",
			"SERVICE_NAMESPACE": "default",
			"OVERLAY_LABELS":    toYamlString(t, map[string]string{"region!": "narnia"}),
		})
		_, err := GetConfig()
		require.ErrorContains(t, err, `invalid overlay labels: Invalid value: "region!": name part must consist of alphanumeric characters, '-', '_' or '.'`)
	})
}

func setEnv(t *testing.T, env map[string]string) {
	for key, value := range env {
		t.Setenv(key, value)
	}
}

func toYamlString(t *testing.T, value any) string {
	data, err := yaml.Marshal(value)
	require.NoError(t, err)
	return string(data)
}
