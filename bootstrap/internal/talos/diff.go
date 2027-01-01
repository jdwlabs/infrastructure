package talos

import (
	"net"
	"regexp"
	"strings"
)

var (
	hunkHeader = regexp.MustCompile(`^@@ [-+0-9, ]+ @@`)
	yamlEntry  = regexp.MustCompile(`^(\s*(?:- )?)([A-Za-z0-9_./-]+):(?: (.*))?$`)
	yamlIndent = regexp.MustCompile(`^\s*(?:- )?`)

	hostname = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62})?(\.[a-z0-9]([a-z0-9-]{0,62})?)*$`)
	// No login: an "@" may only start a digest.
	imageRef = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+(:[A-Za-z0-9._-]+)?(@sha256:[0-9a-f]{64})?$`)
	number   = regexp.MustCompile(`^[0-9]{1,6}$`)
	boolean  = regexp.MustCompile(`^(true|false)$`)
	duration = regexp.MustCompile(`^([0-9]+(ns|us|ms|s|m|h))+$`)
)

// shown are the settings whose values may be shown, each with the only form its
// value may then have.
var shown = map[string]func(string) bool{
	"hostname":                       hostname.MatchString,
	"image":                          imageRef.MatchString,
	"mtu":                            number.MatchString,
	"port":                           number.MatchString,
	"maxPods":                        number.MatchString,
	"metric":                         number.MatchString,
	"vlanId":                         number.MatchString,
	"enabled":                        boolean.MatchString,
	"disabled":                       boolean.MatchString,
	"dhcp":                           boolean.MatchString,
	"wipe":                           boolean.MatchString,
	"allowSchedulingOnControlPlanes": boolean.MatchString,
	"forwardKubeDNSToHost":           boolean.MatchString,
	"resolveMemberNames":             boolean.MatchString,
	"timeout":                        duration.MatchString,
	"interval":                       duration.MatchString,
	"ttl":                            duration.MatchString,
	"address":                        address,
	"gateway":                        address,
}

func address(value string) bool {
	if net.ParseIP(value) != nil {
		return true
	}
	_, _, err := net.ParseCIDR(value)
	return err == nil
}

// redactedDiff takes the difference out of what a dry run answers, with every
// value hidden that is not known to be harmless. The difference is one of whole
// machine configs, which hold the cluster's keys and tokens, also in the lines
// around a change, and in free text that cannot be told from settings. It
// returns "" for an answer without a difference.
func redactedDiff(details string) string {
	_, diff, found := strings.Cut(details, "Config diff:")
	if !found {
		return ""
	}
	diff = strings.Trim(diff, "\n")
	if diff == "No changes." {
		return diff
	}

	var out []string
	inHunk := false
	for _, line := range strings.Split(diff, "\n") {
		if header := hunkHeader.FindString(line); header != "" {
			inHunk = true
			out = append(out, header)
			continue
		}
		if !inHunk {
			if line == "--- a" || line == "+++ b" {
				out = append(out, line)
			}
			continue
		}
		if line == "" {
			out = append(out, line)
			continue
		}
		sign, body := line[:1], line[1:]
		out = append(out, sign+redactedLine(body))
	}
	return strings.Join(out, "\n")
}

func redactedLine(body string) string {
	if trimmed := strings.TrimSpace(body); trimmed == "" || trimmed == "---" {
		return body
	}
	entry := yamlEntry.FindStringSubmatch(body)
	if entry == nil {
		return yamlIndent.FindString(body) + "<hidden>"
	}
	indent, key, value := entry[1], entry[2], entry[3]
	switch allowed := shown[key]; {
	// A name with nothing after it, or an empty list or map, gives nothing away.
	case value == "", value == "{}", value == "[]", value == "null":
		return body
	case allowed != nil && allowed(value):
		return body
	}
	return indent + key + ": <hidden>"
}
