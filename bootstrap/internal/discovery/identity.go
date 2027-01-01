package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// vmIdentityTimeout bounds each question about a VM; a hung host must not stall
// the run.
const vmIdentityTimeout = 20 * time.Second

// VMUUID returns the SMBIOS UUID of a VM, which the machine itself reports as its
// system UUID. exists is false only when the cluster lists its VMs and vmid is
// not one of them.
func (s *Scanner) VMUUID(ctx context.Context, vmid int) (uuid string, exists bool, err error) {
	var failures []error
	for _, host := range s.nodeIPs {
		// Any Proxmox node answers for the whole cluster.
		list, err := s.output(ctx, host, "pvesh get /cluster/resources --type vm --output-format json")
		if err != nil {
			failures = append(failures, err)
			continue
		}
		node, err := vmNode(list, vmid)
		if err != nil || node == "" {
			return "", false, err
		}
		config, err := s.output(ctx, host, fmt.Sprintf("pvesh get /nodes/%s/qemu/%d/config --output-format json", node, vmid))
		if err != nil {
			return "", true, err
		}
		uuid, err := smbiosUUID(config)
		return uuid, true, err
	}
	if len(failures) == 0 {
		return "", false, errors.New("no Proxmox node is configured")
	}
	return "", false, errors.Join(failures...)
}

// output runs a command on a Proxmox host and gives up with ctx.
func (s *Scanner) output(ctx context.Context, host net.IP, command string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, vmIdentityTimeout)
	defer cancel()

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		client, err := s.getConn(host)
		if err != nil {
			done <- result{err: err}
			return
		}
		session, err := client.NewSession()
		if err != nil {
			done <- result{err: err}
			return
		}
		defer func() { _ = session.Close() }()
		out, err := session.Output(command)
		done <- result{out, err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("%s on %s: %w", command, host, r.err)
		}
		return r.out, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%s on %s: %w", command, host, ctx.Err())
	}
}

// vmNode finds the node of a VM in the cluster's resource list, "" if it is not
// listed.
func vmNode(list []byte, vmid int) (string, error) {
	var resources []struct {
		VMID int    `json:"vmid"`
		Node string `json:"node"`
	}
	if err := json.Unmarshal(list, &resources); err != nil {
		return "", fmt.Errorf("parse the Proxmox VM list: %w", err)
	}
	// An empty list is more likely a failure to see the cluster than no VM at all.
	if len(resources) == 0 {
		return "", errors.New("the Proxmox VM list is empty")
	}
	for _, r := range resources {
		if r.VMID == vmid {
			return r.Node, nil
		}
	}
	return "", nil
}

// smbiosUUID reads the uuid out of a VM config's smbios1 option.
func smbiosUUID(config []byte) (string, error) {
	var parsed struct {
		SMBIOS1 string `json:"smbios1"`
	}
	if err := json.Unmarshal(config, &parsed); err != nil {
		return "", fmt.Errorf("parse the VM config: %w", err)
	}
	for _, field := range strings.Split(parsed.SMBIOS1, ",") {
		if uuid, ok := strings.CutPrefix(field, "uuid="); ok && uuid != "" {
			return uuid, nil
		}
	}
	return "", errors.New("the VM config has no SMBIOS UUID")
}
