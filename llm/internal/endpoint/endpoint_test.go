package endpoint

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOpenRouter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		provider string
		baseURL  string
		want     bool
	}{
		{"provider_name", "openrouter", "", true},
		{"provider_name_case_insensitive", "OpenRouter", "", true},
		{"base_url", "anything", "https://openrouter.ai/api/v1", true},
		{"base_url_substring", "gw", "https://gw.example/openrouter.ai/v1", true},
		{"neither", "proxy", "https://api.example.com/v1", false},
		{"empty", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, OpenRouter(tc.provider, tc.baseURL))
		})
	}
}
