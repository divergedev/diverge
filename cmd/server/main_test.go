package main

import (
	"log/slog"
	"testing"

	"github.com/divergedev/diverge/internal/server/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestResolveGCNamespaces(t *testing.T) {
	assert.Equal(t, []string{metav1.NamespaceAll}, resolveGCNamespaces(nil, "default", ""))
	assert.Equal(t, []string{"team-a", "default"}, resolveGCNamespaces([]string{"team-a"}, "default", ""))
	assert.Equal(t, []string{"team-a", "default"}, resolveGCNamespaces([]string{"team-a", "default"}, "default", ""))
	assert.Equal(t, []string{"watch-a", "watch-b", "dev"}, resolveGCNamespaces(nil, "dev", "watch-a, watch-b"))
	assert.Equal(t, []string{"team-a"}, resolveGCNamespaces([]string{"team-a"}, "", ""))
}

func TestValidateResolverPort(t *testing.T) {
	assert.NoError(t, validateResolverPort(0, ":8443", ":9090"))
	assert.NoError(t, validateResolverPort(8082, ":8443", ":9090"))
	assert.Error(t, validateResolverPort(-1, ":8443", ":9090"))
	assert.Error(t, validateResolverPort(65536, ":8443", ":9090"))
	assert.Error(t, validateResolverPort(8081, ":8443", ":9090"))
	assert.Error(t, validateResolverPort(8443, ":8443", ":9090"))
	assert.Error(t, validateResolverPort(9090, "127.0.0.1:8443", "0.0.0.0:9090"))
}

func TestBuildAuthProvider_DisableTokenReview(t *testing.T) {
	tr := auth.NewTokenReviewProvider(nil, []string{"diverge-server"})

	_, err := buildAuthProvider(slog.Default(), nil, nil, tr, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--disable-token-review")

	prov, err := buildAuthProvider(slog.Default(), &auth.OIDCProvider{}, nil, tr, true)
	require.NoError(t, err)
	require.NotNil(t, prov)

	provDefault, err := buildAuthProvider(slog.Default(), nil, nil, tr, false)
	require.NoError(t, err)
	assert.Equal(t, tr, provDefault)
}
