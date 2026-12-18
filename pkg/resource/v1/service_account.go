package v1

import (
	"slices"
	"strings"
)

type ServiceAccount struct {
	Token      string               `json:"token,omitempty"`
	Roles      []ServiceAccountRole `json:"roles,omitempty"`
	WorkerName string               `json:"workerName,omitempty"`

	Meta
}

func (serviceAccount *ServiceAccount) SetVersion(_ uint64) {}

// WorkerAccountPrefix names the accounts the worker issuer creates, one per worker.
const WorkerAccountPrefix = "grove-worker-"

// WorkerRestricted reports whether this is a worker's own credential (bound to a worker, or
// named like one) without compute:read. Such an account reaches only its own worker and that
// worker's VMs, so every route and listener that reaches into an arbitrary VM refuses it.
func (serviceAccount *ServiceAccount) WorkerRestricted() bool {
	if serviceAccount == nil {
		return false
	}
	if slices.Contains(serviceAccount.Roles, ServiceAccountRoleComputeRead) {
		return false
	}
	return serviceAccount.WorkerName != "" || strings.HasPrefix(serviceAccount.Name, WorkerAccountPrefix)
}

func (serviceAccount *ServiceAccount) Match(filter Filter) bool {
	return false
}
