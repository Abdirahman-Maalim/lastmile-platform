package store

import (
	"testing"
	"time"
)

func TestReceiptCheck(t *testing.T) {
	phone := time.Date(2026, 12, 26, 9, 14, 6, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := phone.Add(d); return &v }
	cases := []struct {
		name string
		run  Run
		want string
	}{
		{"no receipt", Run{Status: RunDelivered, DeliveredAt: at(0)}, ""},
		{"agrees", Run{Status: RunDelivered, DeliveredAt: at(0), ReceiptStatus: ReceiptDelivered, ReceiptAt: at(-5 * time.Second)}, ReceiptOK},
		{"late but agrees", Run{Status: RunLate, DeliveredAt: at(0), ReceiptStatus: ReceiptDelivered, ReceiptAt: at(2 * time.Second)}, ReceiptOK},
		{"too early", Run{Status: RunDelivered, DeliveredAt: at(0), ReceiptStatus: ReceiptDelivered, ReceiptAt: at(-3 * time.Minute)}, ReceiptEarly},
		{"failed but arrived", Run{Status: RunDelivered, DeliveredAt: at(0), ReceiptStatus: ReceiptFailed, ReceiptAt: at(0)}, ReceiptFalseFailure},
		{"delivered but missing", Run{Status: RunMissing, ReceiptStatus: ReceiptDelivered, ReceiptAt: at(0)}, ReceiptFalseDelivery},
		{"failed and missing", Run{Status: RunMissing, ReceiptStatus: ReceiptFailed, ReceiptAt: at(0)}, ReceiptOK},
		{"our phone at fault", Run{Status: RunMissing, Classification: "probe", ReceiptStatus: ReceiptDelivered, ReceiptAt: at(0)}, ""},
		{"still waiting", Run{Status: RunSent, ReceiptStatus: ReceiptDelivered, ReceiptAt: at(0)}, ""},
	}
	for _, c := range cases {
		if got := receiptCheck(c.run); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
