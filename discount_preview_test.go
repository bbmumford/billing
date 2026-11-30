package billing

import (
	"context"
	"errors"
	"math"
	"testing"
)

// previewingProvider is the keyRecordingProvider with the optional
// InvoicePreviewer surface: it records every preview it is asked for, and the
// order of attaches and previews, answering the preview or error a test sets.
type previewingProvider struct {
	keyRecordingProvider
	previews []InvoicePreviewInput
	order    []string
	answer   InvoicePreview
	err      error
}

func (p *previewingProvider) AttachDiscount(ctx context.Context, in DiscountAttachInput) (string, error) {
	p.order = append(p.order, "attach")
	return p.keyRecordingProvider.AttachDiscount(ctx, in)
}

func (p *previewingProvider) PreviewInvoice(_ context.Context, in InvoicePreviewInput) (InvoicePreview, error) {
	p.order = append(p.order, "preview")
	p.previews = append(p.previews, in)
	return p.answer, p.err
}

// discountFixture stores the catalog discount plan5, a customer in pa with the
// provider customer cus_1 and that customer's subscription sub_1.
func discountFixture(t *testing.T, s Store) *Customer {
	t.Helper()
	if err := s.UpsertDiscount(ctx, &Discount{DiscountID: "plan5", Partition: CatalogPartition, Type: "percentage", Value: 5, Active: true}); err != nil {
		t.Fatal(err)
	}
	cust := &Customer{Partition: "pa", UserID: "u1", ProviderRef: "cus_1"}
	if err := s.CreateCustomer(ctx, cust); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSubscription(ctx, &Subscription{Partition: "pa", CustomerID: cust.ID, PriceID: "price", ProviderRef: "sub_1", Status: "active", Quantity: 1}); err != nil {
		t.Fatal(err)
	}
	return cust
}

// A fresh apply reads the provider's preview of the subscription's next invoice
// after the attach and answers what this discount takes off it, summed over its
// entries, and the subtotal after every discount on it; another coupon's amount
// is not this discount's.
func TestApplyDiscountAnswersTheAmountsOfTheProvidersInvoicePreview(t *testing.T) {
	eachStore(t, func(t *testing.T, s Store) {
		cust := discountFixture(t, s)
		prov := &previewingProvider{answer: InvoicePreview{SubtotalCents: 10000, Discounts: []InvoiceDiscount{
			{CouponRef: "plan5", AmountCents: 400}, {CouponRef: "other", AmountCents: 1000}, {CouponRef: "plan5", AmountCents: 100},
		}}}
		res, err := newService(t, s, prov).ApplyDiscount(ctx, "pa", cust.ID, "sub_1", "plan5", "k1")
		if err != nil {
			t.Fatalf("ApplyDiscount: %v", err)
		}
		if res != (ApplyDiscountResult{AppliedAmountCents: 500, NewSubtotalCents: 8500, Previewed: true}) {
			t.Fatalf("result = %+v, want 500 off and 8500 after, previewed", res)
		}
		if len(prov.previews) != 1 || prov.previews[0] != (InvoicePreviewInput{CustomerRef: "cus_1", SubscriptionRef: "sub_1"}) {
			t.Fatalf("previews = %+v, want one of cus_1's sub_1", prov.previews)
		}
		if len(prov.order) != 2 || prov.order[0] != "attach" || prov.order[1] != "preview" {
			t.Fatalf("provider asked %v, want the attach and then the preview", prov.order)
		}
	})
}

// A customer-wide apply previews the customer's next invoice, naming no
// subscription, and answers its amounts the same way.
func TestApplyDiscountCustomerWidePreviewsTheCustomersNextInvoice(t *testing.T) {
	eachStore(t, func(t *testing.T, s Store) {
		cust := discountFixture(t, s)
		prov := &previewingProvider{answer: InvoicePreview{SubtotalCents: 2000, Discounts: []InvoiceDiscount{{CouponRef: "plan5", AmountCents: 100}}}}
		res, err := newService(t, s, prov).ApplyDiscount(ctx, "pa", cust.ID, "", "plan5", "k1")
		if err != nil {
			t.Fatalf("ApplyDiscount: %v", err)
		}
		if res != (ApplyDiscountResult{AppliedAmountCents: 100, NewSubtotalCents: 1900, Previewed: true}) {
			t.Fatalf("result = %+v, want 100 off and 1900 after, previewed", res)
		}
		if len(prov.previews) != 1 || prov.previews[0] != (InvoicePreviewInput{CustomerRef: "cus_1"}) {
			t.Fatalf("previews = %+v, want one of cus_1's next invoice", prov.previews)
		}
	})
}

// An apply that took is answered as taken whatever the preview does: a preview
// the provider refuses, or amounts outside the contract's int32, answer zero and
// not previewed, with no error and the use kept; a replay asks for no preview.
func TestApplyDiscountKeepsATakenApplyWhenThePreviewFails(t *testing.T) {
	for name, prov := range map[string]*previewingProvider{
		"refused":       {err: errors.New("preview refused")},
		"past int32":    {answer: InvoicePreview{SubtotalCents: math.MaxInt32 + 1}},
		"negative left": {answer: InvoicePreview{SubtotalCents: 100, Discounts: []InvoiceDiscount{{CouponRef: "plan5", AmountCents: 200}}}},
		"negative off":  {answer: InvoicePreview{SubtotalCents: 100, Discounts: []InvoiceDiscount{{CouponRef: "plan5", AmountCents: -5}}}},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s Store) {
				cust := discountFixture(t, s)
				prov := &previewingProvider{answer: prov.answer, err: prov.err}
				svc := newService(t, s, prov)
				res, err := svc.ApplyDiscount(ctx, "pa", cust.ID, "sub_1", "plan5", "k1")
				if err != nil || res != (ApplyDiscountResult{}) {
					t.Fatalf("ApplyDiscount = %+v, %v; want the zero result and no error", res, err)
				}
				if ok, err := s.IsDiscountApplied(ctx, "pa", "sub_1", "plan5"); err != nil || !ok {
					t.Fatalf("IsDiscountApplied = %v, %v; want the application kept", ok, err)
				}
				again, err := svc.ApplyDiscount(ctx, "pa", cust.ID, "sub_1", "plan5", "k1")
				if err != nil || !again.AlreadyApplied || len(prov.previews) != 1 {
					t.Fatalf("replay = %+v, %v with %d previews; want AlreadyApplied and no second preview", again, err, len(prov.previews))
				}
			})
		})
	}
}
