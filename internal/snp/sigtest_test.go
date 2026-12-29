package snp

import "testing"

func TestReleaseSigVerifies(t *testing.T) {
	if _, err := VerifyBundleBytes(EmbeddedProtocolJSON(), EmbeddedBundleSignature(), PinnedPublicKeyPEM(), PinnedKeyID(), SHA256Ref(EmbeddedProtocolJSON())); err != nil {
		t.Fatal(err)
	}
}
