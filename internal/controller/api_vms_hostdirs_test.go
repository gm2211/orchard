package controller //nolint:testpackage // drives the unexported hostDirs check

import (
	"testing"

	storepkg "github.com/cirruslabs/orchard/internal/controller/store"
	v1 "github.com/cirruslabs/orchard/pkg/resource/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type hostDirsTestStore struct {
	storepkg.Store

	settings v1.ClusterSettings
}

type hostDirsTestTxn struct {
	storepkg.Transaction

	db *hostDirsTestStore
}

func (s *hostDirsTestStore) View(cb func(storepkg.Transaction) error) error {
	return cb(&hostDirsTestTxn{db: s})
}

func (tx *hostDirsTestTxn) GetClusterSettings() (*v1.ClusterSettings, error) {
	settings := tx.db.settings

	return &settings, nil
}

func TestHostDirPoliciesFromOptionsAddToClusterSettings(t *testing.T) {
	const models, xcode = "/Users/Shared/models", "/Applications/Xcode.app"

	store := &hostDirsTestStore{settings: v1.ClusterSettings{
		HostDirPolicies: []v1.HostDirPolicy{{PathPrefix: xcode, ReadOnly: true}},
	}}

	newController := func(opts ...Option) *Controller {
		controller := &Controller{store: store, logger: zap.NewNop().Sugar()}
		for _, opt := range opts {
			opt(controller)
		}

		return controller
	}

	policy := WithHostDirPolicies(v1.HostDirPolicy{PathPrefix: models, ReadOnly: true})

	for _, tc := range []struct {
		name       string
		controller *Controller
		hostDir    v1.HostDir
		allowed    bool
	}{
		{"no option", newController(WithInsecureAllowHostDirs()), v1.HostDir{Path: models, ReadOnly: true}, false},
		{"option", newController(WithInsecureAllowHostDirs(), policy), v1.HostDir{Path: models, ReadOnly: true}, true},
		{"cluster settings still count", newController(WithInsecureAllowHostDirs(), policy),
			v1.HostDir{Path: xcode, ReadOnly: true}, true},
		{"writable", newController(WithInsecureAllowHostDirs(), policy), v1.HostDir{Path: models}, false},
		{"sibling", newController(WithInsecureAllowHostDirs(), policy),
			v1.HostDir{Path: models + "-other", ReadOnly: true}, false},
		{"parent", newController(WithInsecureAllowHostDirs(), policy),
			v1.HostDir{Path: "/Users/Shared", ReadOnly: true}, false},
		{"dot dot", newController(WithInsecureAllowHostDirs(), policy),
			v1.HostDir{Path: models + "/../secret", ReadOnly: true}, false},
		{"sharing disabled", newController(policy), v1.HostDir{Path: models, ReadOnly: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.hostDir.Name = "share"
			require.Equal(t, tc.allowed, tc.controller.validateHostDirs([]v1.HostDir{tc.hostDir}) == nil)
		})
	}

	require.Len(t, store.settings.HostDirPolicies, 1, "the option must not change the cluster settings")
}
