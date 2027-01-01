package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

// vmIdentityTimeout bounds each question about a VM; a hung host must not stall
// the run.
const vmIdentityTimeout = 20 * time.Second

// VMUUID returns the SMBIOS UUID of a VM, which the machine itself reports as its
// system UUID. exists is false only when the cluster lists its VMs and vmid is
// not one of them. downHost names the VM's Proxmox host if it is down, and the
// UUID then comes from another host's copy of the settings.
func (s *Scanner) VMUUID(ctx context.Context, vmid int) (uuid string, exists bool, downHost string, err error) {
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
			return "", false, "", err
		}
		config, err := s.output(ctx, host, fmt.Sprintf("pvesh get /nodes/%s/qemu/%d/config --output-format json", node, vmid))
		if err != nil {
			uuid, down, downErr := s.uuidOnDownHost(ctx, host, node, vmid)
			if downErr != nil {
				return "", true, "", errors.Join(err, downErr)
			}
			if !down {
				return "", true, "", err
			}
			return uuid, true, node, nil
		}
		uuid, err := smbiosUUID(config)
		return uuid, true, "", err
	}
	if len(failures) == 0 {
		return "", false, "", errors.New("no Proxmox node is configured")
	}
	return "", false, "", errors.Join(failures...)
}

// nodeName is what a Proxmox node can be called, and is safe in a command.
var nodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

// uuidOnDownHost reads the VM's settings from the cluster file system, which
// every host holds, if the cluster says the VM's own host is down. Only a host
// with quorum is believed: without it the copy may be stale.
func (s *Scanner) uuidOnDownHost(ctx context.Context, host net.IP, node string, vmid int) (uuid string, down bool, err error) {
	if !nodeName.MatchString(node) {
		return "", false, fmt.Errorf("unexpected Proxmox node name %q", node)
	}
	out, err := s.output(ctx, host, "cat /etc/pve/.members")
	if err != nil {
		return "", false, err
	}
	var members struct {
		Cluster struct {
			Quorate int `json:"quorate"`
		} `json:"cluster"`
		Nodelist map[string]struct {
			Online int `json:"online"`
		} `json:"nodelist"`
	}
	if err := json.Unmarshal(out, &members); err != nil {
		return "", false, fmt.Errorf("parse the Proxmox member list: %w", err)
	}
	member, listed := members.Nodelist[node]
	if !listed || member.Online != 0 {
		return "", false, nil
	}
	if members.Cluster.Quorate != 1 {
		return "", false, fmt.Errorf("the Proxmox host %s is down and the cluster has no quorum, "+
			"so the VM's settings held by %s may be stale: bring the host back or restore quorum", node, host)
	}
	config, err := s.output(ctx, host, fmt.Sprintf("cat /etc/pve/nodes/%s/qemu-server/%d.conf", node, vmid))
	if err != nil {
		return "", false, fmt.Errorf("the Proxmox host %s is down and the VM's settings could not be read: %w", node, err)
	}
	uuid, err = confUUID(string(config))
	if err != nil {
		return "", false, fmt.Errorf("the Proxmox host %s is down: %w", node, err)
	}
	return uuid, true, nil
}

// confUUID reads the uuid out of a VM's settings file. Sections after the first
// hold snapshots and changes not yet applied, which the machine does not run.
func confUUID(conf string) (string, error) {
	for _, line := range strings.Split(conf, "\n") {
		if strings.HasPrefix(line, "[") {
			break
		}
		if value, ok := strings.CutPrefix(line, "smbios1:"); ok {
			return uuidOption(strings.TrimSpace(value))
		}
	}
	return "", errors.New("the VM config has no SMBIOS UUID")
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
		client, err := s.getConnContext(ctx, host)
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
	return uuidOption(parsed.SMBIOS1)
}

func uuidOption(smbios1 string) (string, error) {
	for _, field := range strings.Split(smbios1, ",") {
		if uuid, ok := strings.CutPrefix(field, "uuid="); ok && uuid != "" {
			return uuid, nil
		}
	}
	return "", errors.New("the VM config has no SMBIOS UUID")
}
