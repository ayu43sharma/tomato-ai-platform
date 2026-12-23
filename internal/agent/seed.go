package agent

import (
	"context"
	"encoding/json"
	"time"
)

// Seed (re)creates the mock orders. Times are relative to now, so the demo
// behaves the same on any day.
func (a *Agent) Seed(ctx context.Context) error {
	now := time.Now()
	min := func(n int) time.Time { return now.Add(time.Duration(n) * time.Minute) }
	p := func(t time.Time) *time.Time { return &t }
	orders := []Order{
		{ID: "TMT-1001", Customer: "Asha", Phone: "+91 90000 00001", Restaurant: "Biryani House", Status: "delivered", PlacedAt: min(-150), Delivered: p(min(-55)), Promised: 40,
			Items: []LineItem{{"Chicken Biryani", 320}, {"Raita", 60}}},
		{ID: "TMT-1002", Customer: "Vikram", Phone: "+91 90000 00002", Restaurant: "Pizza Corner", Status: "delivered", PlacedAt: min(-90), Delivered: p(min(-52)), Promised: 40,
			Items: []LineItem{{"Margherita Pizza", 299}, {"Garlic Bread", 149}, {"Cold Coffee", 120}}},
		{ID: "TMT-1003", Customer: "Meera", Phone: "+91 90000 00003", Restaurant: "Dosa Point", Status: "out_for_delivery", PlacedAt: min(-20), Promised: 45,
			Items: []LineItem{{"Masala Dosa", 140}, {"Filter Coffee", 60}}},
		{ID: "TMT-1004", Customer: "Imran", Phone: "+91 90000 00004", Restaurant: "Family Feast", Status: "cancelled", PlacedAt: min(-200), Promised: 40,
			Items: []LineItem{{"Party Thali", 1450}}},
		{ID: "TMT-1005", Customer: "Neha", Phone: "+91 90000 00005", Restaurant: "Biryani House", Status: "delivered", PlacedAt: min(-3000), Delivered: p(min(-2960)), Promised: 45,
			Items: []LineItem{{"Paneer Biryani", 280}}},
	}
	for _, o := range orders {
		items, _ := json.Marshal(o.Items)
		total := 0
		for _, i := range o.Items {
			total += i.Price
		}
		if _, err := a.ST.DB.Exec(ctx, `INSERT INTO orders(id,customer,phone,restaurant,items,amount_inr,status,placed_at,delivered_at,promised_min)
			VALUES($1,$2,$3,$4,$5::text::jsonb,$6,$7,$8,$9,$10) ON CONFLICT(id) DO UPDATE SET status=$7, placed_at=$8, delivered_at=$9`,
			o.ID, o.Customer, o.Phone, o.Restaurant, string(items), total, o.Status, o.PlacedAt, o.Delivered, o.Promised); err != nil {
			return err
		}
	}
	_, err := a.ST.DB.Exec(ctx, `DELETE FROM refunds; DELETE FROM agent_sessions`)
	return err
}
