package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/kubectl"
	"github.com/jdwlabs/infrastructure/bootstrap/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const olderWorker = "worker-0 Ready <none> 1d v1.35.4 127.0.0.20 <none> Talos\n" +
	"worker-1 Ready <none> 1d v1.36.0 127.0.0.21 <none> Talos\n"

func TestReconcile_SendsNoConfigAtAnotherKubernetesVersion(t *testing.T) {
	for name, tt := range map[string]struct {
		arrange func(t *testing.T, c *liveCluster)
		want    []string
	}{
		"tfvars ahead": {
			arrange: func(_ *testing.T, c *liveCluster) { c.app.Cfg.KubernetesVersion = "v1.37.1" },
			want: []string{"kubernetes_version is v1.37.1", "kubelet of worker-0 runs v1.36.0",
				"talops upgrade-k8s --to <version> --node <control plane address> --apply"},
		},
		"an upgrade stopped between the kubelets": {
			arrange: func(t *testing.T, c *liveCluster) { c.set(t, "nodes", olderWorker) },
			want:    []string{"kubelet of worker-0 runs v1.35.4", "talops upgrade-k8s"},
		},
		"the API cannot be asked": {
			arrange: func(t *testing.T, c *liveCluster) {
				require.NoError(t, os.WriteFile(filepath.Join(c.bin, "kubectl"), []byte("#!/bin/sh\nexit 1\n"), 0755))
			},
			want: []string{"could not be read", "apply-config --file <file> --dry-run"},
		},
	} {
		for kind, plan := range map[string]types.ReconcilePlan{
			"new config": {UpdateConfigs: []types.VMID{300}},
			"new node":   {AddWorkers: []types.VMID{300}},
		} {
			t.Run(name+" "+kind, func(t *testing.T) {
				c := bothWorkers(t)
				tt.arrange(t, c)

				err := c.reconfigure(t, plan)

				require.Error(t, err)
				for _, want := range tt.want {
					assert.ErrorContains(t, err, want)
				}
				assert.Empty(t, applies(t, c))
				assert.Equal(t, -1, firstCall(c.calls(t), "talos apply"))
			})
		}
	}
}

// An upgrade moves the API servers before any kubelet.
func TestUpdateConfigs_ComparesTheAPIServerVersion(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "apiservers", "kube-apiserver-cp-0 registry.k8s.io/kube-apiserver:v1.37.1\n")
	deployed := c.deployed(t)

	err := c.app.checkKubernetesVersion(context.Background(), kubectlClient(c), &deployed, &types.ReconcilePlan{})

	require.ErrorContains(t, err, "kube-apiserver-cp-0 runs v1.37.1")

	c.set(t, "apiservers", "")
	err = c.app.checkKubernetesVersion(context.Background(), kubectlClient(c), &deployed, &types.ReconcilePlan{})
	require.ErrorContains(t, err, "no kube-apiserver pod is listed")
}

func TestKubernetesVersion_LeavesOutTheAPIServerOfALeavingControlPlane(t *testing.T) {
	c := newLiveCluster(t)
	c.set(t, "apiservers", "kube-apiserver-cp-0 registry.k8s.io/kube-apiserver:v1.35.4\n"+
		"kube-apiserver-cp-1 registry.k8s.io/kube-apiserver:v1.36.0\n")
	deployed := c.deployed(t)

	err := c.app.checkKubernetesVersion(context.Background(), kubectlClient(c), &deployed,
		&types.ReconcilePlan{RemoveControlPlanes: []types.VMID{200}})

	require.NoError(t, err)
}

func TestReconcilePlan_ShowsWhatEachConfigChanges(t *testing.T) {
	c := newLiveCluster(t)
	c.reconcilable(t)
	c.app.Cfg.ForceReconfigure = true
	c.set(t, "apiservers", "kube-apiserver-cp-0 registry.k8s.io/kube-apiserver:v1.35.4\n")

	err := c.app.RunReconcile(context.Background())

	require.ErrorContains(t, err, "kube-apiserver-cp-0 runs v1.35.4")
	assert.Contains(t, c.console.String(), "what its new config changes")
	assert.Contains(t, c.console.String(), "+  changed at 127.0.0.10")
}

func kubectlClient(c *liveCluster) *kubectl.Client { return kubectl.NewClient(c.app.Logger) }
