package agent

import (
	"testing"
	"time"
)

func TestPolicy(t *testing.T) {
	now := time.Now()
	del := now.Add(-time.Hour)
	o := &Order{Amount: 1200, Status: "delivered", PlacedAt: del.Add(-100 * time.Minute), Delivered: &del, Promised: 40, Items: []LineItem{{"Raita", 60}}}
	for _, c := range []struct {
		reason, item string
		ok           bool
		max          int
		approval     bool
	}{
		{"late_delivery", "", true, 600, true},
		{"cold_food", "", true, 600, true},
		{"missing_item", "raita", true, 60, false},
		{"missing_item", "naan", false, 0, false},
		{"not_delivered", "", false, 0, false},
		{"because", "", false, 0, false},
	} {
		r := Policy(o, c.reason, c.item)
		if r.Eligible != c.ok || r.MaxINR != c.max || r.NeedsApproval != c.approval {
			t.Errorf("%s %s: %+v", c.reason, c.item, r)
		}
	}
	o.Refunded = 1
	if Policy(o, "cold_food", "").Eligible {
		t.Error("second refund allowed")
	}
}
