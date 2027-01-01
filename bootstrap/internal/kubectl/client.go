package kubectl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"time"

	"github.com/jdwlabs/infrastructure/bootstrap/internal/logging"
	"go.uber.org/zap"
)

// execCommandContext allows tests to mock command execution
var execCommandContext = exec.CommandContext

// Client wraps kubectl operations for node lifecycle management
type Client struct {
	logger     *zap.Logger
	kubeconfig string // explicit kubeconfig path (empty = use default)
	audit      *logging.AuditLogger
	context    string // explicit context name (empty = use default)

	// DrainTimeout limits a drain. Zero means DefaultDrainTimeout.
	DrainTimeout time.Duration
}

// NewClient creates a new kubectl client
func NewClient(logger *zap.Logger) *Client {
	return &Client{logger: logger}
}

// SetAuditLogger attaches an audit logger for command tracking
func (c *Client) SetAuditLogger(audit *logging.AuditLogger) {
	c.audit = audit
}

// SetContext sets an explicit context name
func (c *Client) SetContext(name string) {
	c.context = name
}

// baseArgs returns the common args that should prepend all kubectl commands
func (c *Client) baseArgs() []string {
	var args []string
	if c.kubeconfig != "" {
		args = append(args, "--kubeconfig", c.kubeconfig)
	}
	if c.context != "" {
		args = append(args, "--context", c.context)
	}
	return args
}

// auditedCommand builds an AuditedCmd when audit is available, otherwise nil.
// Callers that need audit-aware CombinedOutput/Output should use this.
func (c *Client) auditedCommand(ctx context.Context, args ...string) (*logging.AuditedCmd, *exec.Cmd) {
	fullArgs := append(c.baseArgs(), args...)
	if c.audit != nil {
		ac := c.audit.CommandContext(ctx, "kubectl", fullArgs...)
		return ac, ac.Cmd
	}
	cmd := execCommandContext(ctx, "kubectl", fullArgs...)
	return nil, cmd
}

// cmdString returns a human-readable representation of the command that would be run
func (c *Client) cmdString(args ...string) string {
	fullArgs := append(c.baseArgs(), args...)
	return "kubectl " + strings.Join(fullArgs, " ")
}

// combinedOutput runs CombinedOutput through the audited command if available,
// otherwise falls back to raw exec.
func combinedOutput(ac *logging.AuditedCmd, cmd *exec.Cmd) ([]byte, error) {
	if ac != nil {
		return ac.CombinedOutput()
	}
	return cmd.CombinedOutput()
}

// stdoutOutput runs Output through the audited command if available, otherwise
// falls back to raw exec. On a non-zero exit, stderr is in the *exec.ExitError.
func stdoutOutput(ac *logging.AuditedCmd, cmd *exec.Cmd) ([]byte, error) {
	if ac != nil {
		return ac.Output()
	}
	return cmd.Output()
}

// ErrNodeGone means that the cluster listed its nodes and all of them are
// accounted for, so the one asked for is no longer part of it.
var ErrNodeGone = errors.New("no longer in Kubernetes")

// GetNodeNameByIP finds the Kubernetes node name for a given IP address
func (c *Client) GetNodeNameByIP(ctx context.Context, ip net.IP) (string, error) {
	nodes, err := c.listNodes(ctx)
	if err != nil {
		return "", err
	}
	for _, node := range nodes {
		if node.address == ip.String() {
			return node.name, nil
		}
	}
	return "", fmt.Errorf("node with IP %s not found", ip)
}

// NodeToDrain is GetNodeNameByIP for a node that may have been deleted already.
// It answers ErrNodeGone only if every listed node has one of the recorded
// addresses: one with another address may be this node, still running under an
// address the record does not know.
func (c *Client) NodeToDrain(ctx context.Context, ip net.IP, recorded []net.IP) (string, error) {
	nodes, err := c.listNodes(ctx)
	if err != nil {
		return "", err
	}
	known := make(map[string]bool, len(recorded))
	for _, address := range recorded {
		known[address.String()] = true
	}
	unknown, shared, found := "", "", ""
	listed := make(map[string]string, len(nodes))
	for _, node := range nodes {
		if other, ok := listed[node.address]; ok {
			shared = fmt.Sprintf("nodes %s and %s are both listed at %s", other, node.name, node.address)
			if node.address == ip.String() {
				return "", fmt.Errorf("cannot tell which node is at %s: %s", ip, shared)
			}
		}
		listed[node.address] = node.name
		if node.address == ip.String() {
			found = node.name
		} else if !known[node.address] && unknown == "" {
			unknown = fmt.Sprintf("%s (%s)", node.name, node.address)
		}
	}
	if found != "" {
		return found, nil
	}
	switch {
	case len(nodes) == 0:
		return "", fmt.Errorf("node with IP %s not found: kubectl listed no nodes at all", ip)
	case unknown != "":
		return "", fmt.Errorf("node with IP %s not found, but node %s has an address that is not in the record and may be it", ip, unknown)
	case shared != "":
		return "", fmt.Errorf("node with IP %s not found, but %s, so one of them may be it", ip, shared)
	}
	return "", fmt.Errorf("node with IP %s is %w", ip, ErrNodeGone)
}

type listedNode struct{ name, address string }

func (c *Client) listNodes(ctx context.Context) ([]listedNode, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmdArgs := []string{"get", "nodes", "-o", "wide", "--no-headers"}
	ac, cmd := c.auditedCommand(ctx, cmdArgs...)
	output, err := combinedOutput(ac, cmd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w, output: %s", c.cmdString(cmdArgs...), err, string(output))
	}

	var nodes []listedNode
	for _, line := range strings.Split(string(output), "\n") {
		if fields := strings.Fields(line); len(fields) > 6 {
			nodes = append(nodes, listedNode{name: fields[0], address: fields[5]})
		}
	}
	return nodes, nil
}

// NodeSystemUUIDs maps each listed node to the system UUID its machine reports.
func (c *Client) NodeSystemUUIDs(ctx context.Context) (map[string]string, error) {
	return c.nodeInfo(ctx, "UUID:.status.nodeInfo.systemUUID")
}

// NodeBootIDs maps each listed node to the ID of the boot it last reported.
func (c *Client) NodeBootIDs(ctx context.Context) (map[string]string, error) {
	return c.nodeInfo(ctx, "BOOT:.status.nodeInfo.bootID")
}

func (c *Client) nodeInfo(ctx context.Context, column string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"get", "nodes", "--no-headers", "-o",
		"custom-columns=NAME:.metadata.name," + column}
	ac, cmd := c.auditedCommand(ctx, args...)
	output, err := stdoutOutput(ac, cmd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.cmdString(args...), err)
	}
	values := make(map[string]string)
	for _, line := range strings.Split(string(output), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 {
			// kubectl prints <none> for a field the node does not have.
			values[fields[0]] = strings.TrimPrefix(fields[1], "<none>")
		}
	}
	return values, nil
}

// APIServerVersions maps each API server pod to the version of its image.
func (c *Client) APIServerVersions(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"get", "pods", "-n", "kube-system", "-l", "k8s-app=kube-apiserver", "--no-headers",
		"-o", "custom-columns=NAME:.metadata.name,IMAGE:.spec.containers[0].image"}
	ac, cmd := c.auditedCommand(ctx, args...)
	output, err := stdoutOutput(ac, cmd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.cmdString(args...), err)
	}
	versions := make(map[string]string)
	for _, line := range strings.Split(string(output), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 {
			image, _, _ := strings.Cut(fields[1], "@")
			versions[fields[0]] = image[strings.LastIndex(image, ":")+1:]
		}
	}
	return versions, nil
}

// DefaultDrainTimeout is how long a drain waits for pods to leave.
const DefaultDrainTimeout = 5 * time.Minute

// DrainNode cordons and drains a Kubernetes node
func (c *Client) DrainNode(ctx context.Context, nodeName string) error {
	c.logger.Info("cordoning node", zap.String("node", nodeName))

	cordonArgs := []string{"cordon", nodeName}
	ac, cmd := c.auditedCommand(ctx, cordonArgs...)
	if output, err := combinedOutput(ac, cmd); err != nil {
		return fmt.Errorf("%s: %w, output: %s", c.cmdString(cordonArgs...), err, string(output))
	}

	c.logger.Info("draining node", zap.String("node", nodeName))

	timeout := c.DrainTimeout
	if timeout <= 0 {
		timeout = DefaultDrainTimeout
	}
	// kubectl reports its own timeout, which says more than being killed.
	drainCtx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()

	drainArgs := []string{"drain", nodeName,
		"--ignore-daemonsets",
		"--delete-emptydir-data",
		"--timeout=" + timeout.String(),
	}
	ac, cmd = c.auditedCommand(drainCtx, drainArgs...)
	if output, err := combinedOutput(ac, cmd); err != nil {
		return fmt.Errorf("%s: %w, output: %s", c.cmdString(drainArgs...), err, string(output))
	}

	return nil
}

// DeleteNode removes a node from the Kubernetes cluster
func (c *Client) DeleteNode(ctx context.Context, nodeName string) error {
	c.logger.Info("deleting node from kubernetes", zap.String("node", nodeName))

	deleteArgs := []string{"delete", "node", nodeName}
	ac, cmd := c.auditedCommand(ctx, deleteArgs...)
	if output, err := combinedOutput(ac, cmd); err != nil {
		return fmt.Errorf("%s: %w, output: %s", c.cmdString(deleteArgs...), err, string(output))
	}

	return nil
}

// ClusterInfo runs kubectl cluster-info and returns the output
func (c *Client) ClusterInfo(ctx context.Context) (string, error) {
	cmdArgs := []string{"cluster-info"}
	ac, cmd := c.auditedCommand(ctx, cmdArgs...)
	output, err := combinedOutput(ac, cmd)
	if err != nil {
		return "", fmt.Errorf("%s: %w, output: %s", c.cmdString(cmdArgs...), err, string(output))
	}
	return string(output), nil
}

// GetNodes runs kubectl get nodes -o wide and returns the output
func (c *Client) GetNodes(ctx context.Context) (string, error) {
	cmdArgs := []string{"get", "nodes", "-o", "wide"}
	ac, cmd := c.auditedCommand(ctx, cmdArgs...)
	output, err := combinedOutput(ac, cmd)
	if err != nil {
		return "", fmt.Errorf("%s: %w, output: %s", c.cmdString(cmdArgs...), err, string(output))
	}
	return string(output), nil
}

// KubeNode is a minimal representation of a K8s node parsed from kubectl output
type KubeNode struct {
	Name   string
	Status string // e.g. "Ready", "NotReady,SchedulingDisabled"
	IP     string // INTERNAL-IP
	Roles  string // e.g. "control-plane", "<none>"
	// Version is what the kubelet reports.
	Version string
}

// GetParsedNodes returns structured node information from kubectl get nodes -o wide
func (c *Client) GetParsedNodes(ctx context.Context) ([]KubeNode, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmdArgs := []string{"get", "nodes", "-o", "wide", "--no-headers"}
	ac, cmd := c.auditedCommand(ctx, cmdArgs...)
	output, err := combinedOutput(ac, cmd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w, output: %s", c.cmdString(cmdArgs...), err, string(output))
	}

	var nodes []KubeNode
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		nodes = append(nodes, KubeNode{
			Name:    fields[0],
			Status:  fields[1],
			Roles:   fields[2],
			Version: fields[4],
			IP:      fields[5],
		})
	}
	return nodes, nil
}

// CordonNode marks a node as unschedulable so pods are not placed on it
// while the node is being upgraded or drained.
func (c *Client) CordonNode(ctx context.Context, nodeName string) error {
	c.logger.Info("cordoning node", zap.String("node", nodeName))

	args := []string{"cordon", nodeName}
	ac, cmd := c.auditedCommand(ctx, args...)
	if output, err := combinedOutput(ac, cmd); err != nil {
		return fmt.Errorf("%s: %w, output: %s", c.cmdString(args...), err, string(output))
	}

	return nil
}

// UncordonNode restores a node to schedulable state after an upgrade completes.
func (c *Client) UncordonNode(ctx context.Context, nodeName string) error {
	c.logger.Info("uncordoning node", zap.String("node", nodeName))

	args := []string{"uncordon", nodeName}
	ac, cmd := c.auditedCommand(ctx, args...)
	if output, err := combinedOutput(ac, cmd); err != nil {
		return fmt.Errorf("%s: %w, output: %s", c.cmdString(args...), err, string(output))
	}

	return nil
}

// errLonghornAbsent is a sentinel returned by countDegradedLonghornVolumes when
// kubectl output confirms that the Longhorn CRD or namespace does not exist.
// It is distinct from transient errors so the wait loop can pass the gate safely.
var errLonghornAbsent = fmt.Errorf("longhorn CRD not present in this cluster")

// longhornAbsentPhrases are substrings that the API server emits when a resource
// type is unknown. Only these phrases justify passing the safety gate; anything
// else (TLS errors, connection refused, timeouts) is treated as transient.
var longhornAbsentPhrases = []string{
	`the server doesn't have a resource type`,
	`the server doesn't have a resource type "volumes"`,
	`no matches for kind "Volume" in group "longhorn.io"`,
	`couldn't find resource for`,
}

// isLonghornAbsentOutput returns true when combined kubectl output contains a
// known "resource type not found" phrase from the API server.
func isLonghornAbsentOutput(output string) bool {
	lower := strings.ToLower(output)
	for _, phrase := range longhornAbsentPhrases {
		if strings.Contains(lower, strings.ToLower(phrase)) {
			return true
		}
	}
	return false
}

// WaitForLonghornVolumesHealthy polls until no volumes in volumes.longhorn.io report
// a degraded replica count, or the timeout expires.
//
// Error classification:
//   - "Longhorn absent" (CRD unknown to the API server) → gate is not applicable, return nil immediately.
//   - Transient kubectl error (connection refused, TLS, timeout, etc.) → log warn and keep polling.
//   - Deadline reached while still receiving transient errors → return error (fail closed) so the
//     operator knows the gate could not verify health rather than silently allowing the next node down.
func (c *Client) WaitForLonghornVolumesHealthy(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	var lastErr error

	for {
		degraded, err := c.countDegradedLonghornVolumes(ctx)

		switch {
		case errors.Is(err, errLonghornAbsent):
			// Longhorn is not installed; the gate does not apply.
			return nil
		case err != nil:
			// Transient failure — kubectl could not reach the API server yet.
			// Do not pass the gate; keep polling until deadline.
			lastErr = err
			c.logger.Warn("transient error querying Longhorn volumes — will retry",
				zap.Error(err))
		case degraded == 0:
			return nil
		default:
			lastErr = nil
			c.logger.Info("waiting for Longhorn volumes to heal",
				zap.Int("degraded", degraded),
				zap.Duration("timeout", timeout))
		}

		if time.Now().After(deadline) {
			if lastErr != nil {
				// Never got a clean response — fail closed so the operator is alerted.
				return fmt.Errorf("longhorn health gate could not be verified after %s (last error: %w)", timeout, lastErr)
			}
			return fmt.Errorf("%d degraded Longhorn volume(s) after %s — aborting to protect data", degraded, timeout)
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("longhorn health gate could not be verified: %w", ctx.Err())
			}
			return fmt.Errorf("%d degraded Longhorn volume(s): %w", degraded, ctx.Err())
		case <-ticker.C:
		}
	}
}

// countDegradedLonghornVolumes counts volumes.longhorn.io whose robustness is
// "degraded" or "faulted". Longhorn reports "unknown" for a detached volume,
// which has no replicas to rebuild, so it does not hold the gate. It returns:
//   - (count, nil) — query succeeded; count may be zero (all healthy) or positive.
//   - (0, errLonghornAbsent) — the API server does not know this resource type.
//   - (0, err) — a transient failure (connection error, timeout, etc.).
func (c *Client) countDegradedLonghornVolumes(ctx context.Context) (int, error) {
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	args := []string{
		"get", "volumes.longhorn.io",
		"--all-namespaces",
		"--no-headers",
		"-o", `jsonpath={range .items[*]}{.metadata.name}{"\t"}{.status.robustness}{"\n"}{end}`,
	}
	ac, cmd := c.auditedCommand(queryCtx, args...)
	// Stdout only: a kubectl warning on stderr would otherwise be parsed as a volume.
	output, err := stdoutOutput(ac, cmd)
	if err != nil {
		diagnostic := string(output)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			diagnostic += string(exitErr.Stderr)
		}
		if isLonghornAbsentOutput(diagnostic) {
			return 0, errLonghornAbsent
		}
		return 0, fmt.Errorf("longhorn query failed: %w", err)
	}

	count := 0
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[len(fields)-1] {
		case "degraded", "faulted":
			count++
		}
	}
	return count, nil
}

// WaitForNodeReady polls until the named node reaches Ready status or the timeout expires
func (c *Client) WaitForNodeReady(ctx context.Context, nodeName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		nodes, err := c.GetParsedNodes(ctx)
		if err == nil {
			for _, n := range nodes {
				if n.Name == nodeName && n.Status == "Ready" {
					return nil
				}
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for node %s to become Ready after %s", nodeName, timeout)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
