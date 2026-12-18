package notify

import (
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	secret := []byte("s3cret")
	body := []byte(`{"event":"sms.received"}`)
	now := time.Unix(1_800_000_000, 0)
	h := Sign(secret, now, body)

	if err := Verify(secret, h, body, now.Add(time.Minute), 5*time.Minute); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if Verify(secret, h, []byte(`{"event":"x"}`), now, 5*time.Minute) == nil {
		t.Fatal("tampered body accepted")
	}
	if Verify([]byte("other"), h, body, now, 5*time.Minute) == nil {
		t.Fatal("wrong secret accepted")
	}
	if Verify(secret, h, body, now.Add(10*time.Minute), 5*time.Minute) == nil {
		t.Fatal("replayed old signature accepted")
	}
	for _, bad := range []string{"", "t=1", "v1=abc", "garbage", "t=x,v1=y"} {
		if Verify(secret, bad, body, now, 5*time.Minute) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
