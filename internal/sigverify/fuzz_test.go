package sigverify

import "testing"

func FuzzVerifySSHSignature(f *testing.F) {
	f.Add("-----BEGIN SSH SIGNATURE-----\nU1NIU0lHAAAAAQ==\n-----END SSH SIGNATURE-----\n", "payload")
	f.Add("not a signature", "data")
	f.Fuzz(func(t *testing.T, sig, payload string) {
		if len(sig) > 32<<10 || len(payload) > 32<<10 {
			return
		}
		_, _ = decodeSSHArmor(sig)
		_ = verifySSH(sig, []byte(payload), "test@example.com", &Keyring{})
	})
}
