package sshserver //nolint:testpackage // exercises the unexported password callback

import (
	"net"
	"testing"

	storepkg "github.com/cirruslabs/orchard/internal/controller/store"
	"github.com/cirruslabs/orchard/internal/controller/store/badger"
	v1 "github.com/cirruslabs/orchard/pkg/resource/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const workerA = "worker-a"

type userMeta string

func (u userMeta) User() string          { return string(u) }
func (u userMeta) SessionID() []byte     { return nil }
func (u userMeta) ClientVersion() []byte { return nil }
func (u userMeta) ServerVersion() []byte { return nil }
func (u userMeta) RemoteAddr() net.Addr  { return nil }
func (u userMeta) LocalAddr() net.Addr   { return nil }

// A worker's own credential reaches only its own worker over HTTP; the SSH listener's
// direct-tcpip channels name any VM, so such an account must not sign in there at all.
func TestPasswordCallbackRefusesWorkerAccounts(t *testing.T) {
	logger := zap.NewNop().Sugar()
	store, err := badger.NewBadgerStore(t.TempDir(), true, logger)
	require.NoError(t, err)

	writeConnect := []v1.ServiceAccountRole{v1.ServiceAccountRoleComputeWrite, v1.ServiceAccountRoleComputeConnect}
	accounts := []v1.ServiceAccount{
		{Name: "grove-worker-a", Token: "worker-token", WorkerName: workerA, Roles: writeConnect},
		{Name: "grove-worker-unbound", Token: "unbound-token", Roles: writeConnect},
		{Name: "bound-other-name", Token: "bound-token", WorkerName: workerA, Roles: writeConnect},
		{Name: "operator", Token: "operator-token", Roles: writeConnect},
		{
			Name: "admin", Token: "admin-token", WorkerName: workerA,
			Roles: append([]v1.ServiceAccountRole{v1.ServiceAccountRoleComputeRead}, writeConnect...),
		},
	}
	require.NoError(t, store.Update(func(txn storepkg.Transaction) error {
		for i := range accounts {
			if err := txn.SetServiceAccount(&accounts[i]); err != nil {
				return err
			}
		}
		return nil
	}))

	server := &SSHServer{store: store, logger: logger}
	for _, test := range []struct {
		user, token string
		allowed     bool
	}{
		{"grove-worker-a", "worker-token", false},
		{"grove-worker-unbound", "unbound-token", false},
		{"bound-other-name", "bound-token", false},
		{"operator", "operator-token", true},
		{"admin", "admin-token", true},
	} {
		_, err := server.passwordCallback(userMeta(test.user), []byte(test.token))
		if test.allowed {
			require.NoError(t, err, test.user)
		} else {
			require.Error(t, err, test.user)
		}
	}
}
