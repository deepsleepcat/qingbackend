package platform

import "testing"

func TestVerifyPasswordSupportsArgon2idPHC(t *testing.T) {
	// Synthetic vector from libargon2's argon2id_hash_encoded, using the QA
	// matrix parameters and the fixed 16-byte salt "0123456789abcdef".
	const password = "0123456789abcdef0123456789abcdef"
	const hash = "$argon2id$v=19$m=32768,t=1,p=1$MDEyMzQ1Njc4OWFiY2RlZg$TWPUTrvaGIXoSFGEwsGarrNi9TH4OdJz36KFMv7RFZc"

	if !VerifyPassword(password, hash) {
		t.Fatal("valid libargon2 PHC hash should verify")
	}
	if VerifyPassword(password+"!", hash) {
		t.Fatal("wrong password should not verify")
	}
	if VerifyPassword(password, hash+"=") {
		t.Fatal("unexpected base64 padding should not verify")
	}
}

func TestVerifyPasswordRejectsUnsafeArgon2idParameters(t *testing.T) {
	const password = "test-password"
	const salt = "0123456789abcdef"
	const digest = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

	cases := []string{
		"$argon2id$v=19$m=0,t=1,p=1$" + salt + "$" + digest,
		"$argon2id$v=19$m=131073,t=1,p=1$" + salt + "$" + digest,
		"$argon2id$v=19$m=19456,t=0,p=1$" + salt + "$" + digest,
		"$argon2id$v=19$m=19456,t=2,p=0$" + salt + "$" + digest,
		"$argon2id$v=18$m=19456,t=2,p=1$" + salt + "$" + digest,
	}
	for _, hash := range cases {
		if VerifyPassword(password, hash) {
			t.Fatalf("unsafe or unsupported Argon2id parameters should not verify: %s", hash)
		}
	}
}
