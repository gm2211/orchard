package worker //nolint:testpackage // exercises the unexported vmDialer and capabilities

import (
	"testing"

	"github.com/cirruslabs/orchard/internal/dialer"
	"github.com/cirruslabs/orchard/internal/worker/ondiskname"
	"github.com/cirruslabs/orchard/internal/worker/runtime"
	v1 "github.com/cirruslabs/orchard/pkg/resource/v1"
	"github.com/stretchr/testify/require"
)

func TestGuestAgentTransportOnlyForTart(t *testing.T) {
	odn := ondiskname.New("vm", "uid", 0)

	tartWorker := &Worker{runtime: runtime.NewTart(0)}
	WithGuestAgentTransport()(tartWorker)
	require.True(t, tartWorker.capabilities().Has(v1.WorkerCapabilityGuestAgentTransport))
	require.IsType(t, dialer.DialFunc(nil), tartWorker.vmDialer(odn))

	// Without the option the worker keeps dialing over the network
	networkWorker := &Worker{runtime: runtime.NewTart(0)}
	require.False(t, networkWorker.capabilities().Has(v1.WorkerCapabilityGuestAgentTransport))
	require.Nil(t, networkWorker.vmDialer(odn))

	// Synthetic VMs have no guest agent to relay through
	syntheticWorker := &Worker{runtime: runtime.NewSynthetic()}
	WithGuestAgentTransport()(syntheticWorker)
	require.False(t, syntheticWorker.capabilities().Has(v1.WorkerCapabilityGuestAgentTransport))
	require.Nil(t, syntheticWorker.vmDialer(odn))
}

func TestGuestAgentTransportRefusesUDPEndpoints(t *testing.T) {
	vm := &shutdownScriptTestVM{resource: v1.VM{Meta: v1.Meta{Name: "vm"}}}
	target := v1.ConnectionTarget{VM: &v1.ConnectionTargetVM{Port: 53}}

	guestAgentWorker := &Worker{runtime: runtime.NewTart(0)}
	WithGuestAgentTransport()(guestAgentWorker)
	_, err := guestAgentWorker.endpointBinder(vm)(target, v1.EndpointProtocolUDP)
	require.ErrorIs(t, err, errGuestAgentUDP)
	_, err = guestAgentWorker.endpointBinder(vm)(target, v1.EndpointProtocolTCP)
	require.NoError(t, err)

	// Over the network UDP keeps working
	networkWorker := &Worker{runtime: runtime.NewTart(0)}
	_, err = networkWorker.endpointBinder(vm)(target, v1.EndpointProtocolUDP)
	require.NoError(t, err)
}
