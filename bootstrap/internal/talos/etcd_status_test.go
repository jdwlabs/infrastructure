package talos

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEtcdStatusHealthy(t *testing.T) {
	healthy := EtcdStatus{MemberID: 11, Leader: 22}
	with := func(errors ...string) EtcdStatus {
		s := healthy
		s.Errors = errors
		return s
	}
	for name, tt := range map[string]struct {
		status EtcdStatus
		want   string
	}{
		"healthy":                   {status: healthy},
		"learner":                   {EtcdStatus{MemberID: 11, Leader: 22, Learner: true}, "learner"},
		"no leader":                 {EtcdStatus{MemberID: 11}, "no etcd leader"},
		"another error":             {with("etcdserver: something broke"), "something broke"},
		"another member is full":    {status: with("memberID:33 alarm:NOSPACE ")},
		"this member is full":       {status: with("memberID:11  alarm:NOSPACE")},
		"another member is corrupt": {status: with("memberID:33 alarm:CORRUPT")},
		"this member is corrupt":    {with("memberID:11 alarm:CORRUPT"), "CORRUPT"},
		"unnamed corruption":        {with("alarm:CORRUPT"), "CORRUPT"},
		"unknown alarm":             {with("memberID:33 alarm:SOMETHING"), "SOMETHING"},
		"alarm beside an error":     {with("memberID:33 alarm:NOSPACE", "disk failed"), "it reports: disk failed"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tt.status.Healthy()
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.want)
		})
	}
}
