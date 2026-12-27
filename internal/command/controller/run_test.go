package controller //nolint:testpackage // tests the unexported flag parser

import (
	"testing"

	v1 "github.com/cirruslabs/orchard/pkg/resource/v1"
	"github.com/stretchr/testify/require"
)

func TestParseHostDirPolicies(t *testing.T) {
	policies, err := parseHostDirPolicies([]string{"/Users/Shared/models:ro", "/tmp"}, true)
	require.NoError(t, err)
	require.Equal(t, []v1.HostDirPolicy{{PathPrefix: "/Users/Shared/models", ReadOnly: true}, {PathPrefix: "/tmp"}}, policies)

	policies, err = parseHostDirPolicies(nil, false)
	require.NoError(t, err)
	require.Empty(t, policies)

	_, err = parseHostDirPolicies([]string{"/tmp"}, false)
	require.Error(t, err, "policies without --insecure-allow-host-dirs do nothing, so they are refused")

	_, err = parseHostDirPolicies([]string{"/tmp:rw"}, true)
	require.Error(t, err)

	_, err = parseHostDirPolicies([]string{""}, true)
	require.Error(t, err)
}
