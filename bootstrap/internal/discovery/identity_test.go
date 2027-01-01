package discovery

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVMNode(t *testing.T) {
	list := []byte(`[{"vmid":300,"node":"pve2","type":"qemu"}]`)

	node, err := vmNode(list, 300)
	require.NoError(t, err)
	assert.Equal(t, "pve2", node)

	node, err = vmNode(list, 301)
	require.NoError(t, err)
	assert.Empty(t, node)

	_, err = vmNode([]byte(`[]`), 300)
	assert.Error(t, err, "an empty list must not read as a deleted VM")
}

func TestSMBIOSUUID(t *testing.T) {
	uuid, err := smbiosUUID([]byte(`{"smbios1":"uuid=11111111-2222-3333-4444-555555555555,manufacturer=eA==,base64=1"}`))
	require.NoError(t, err)
	assert.Equal(t, "11111111-2222-3333-4444-555555555555", uuid)

	for _, config := range []string{`{}`, `{"smbios1":"serial=1"}`, `not json`} {
		_, err := smbiosUUID([]byte(config))
		assert.Error(t, err, config)
	}
}
