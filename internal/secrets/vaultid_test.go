package secrets

import "testing"

func TestVaultIDFromData(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"vault 1.1 has no ID", []byte("$ANSIBLE_VAULT;1.1;AES256\nabc"), ""},
		{"vault 1.2 with ID", []byte("$ANSIBLE_VAULT;1.2;AES256;prod\nabc"), "prod"},
		{"plaintext", []byte("KEY=value\n"), ""},
		{"wtmcp vault format", []byte("$WTMCP_VAULT;1;AES256GCM\nabc"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := VaultIDFromData(tt.data); got != tt.want {
				t.Errorf("VaultIDFromData = %q, want %q", got, tt.want)
			}
		})
	}
}
