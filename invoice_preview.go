package billing

import (
	"context"
	"math"
)

// InvoicePreviewer is an OPTIONAL PaymentProvider extension that answers the
// next invoice the provider will raise, as it would raise it now: for the
// subscription SubscriptionRef names, or with no subscription named, the
// customer's next invoice among its subscriptions. Service.ApplyDiscount
// type-asserts on it after attaching a coupon and fills its answer's amounts
// from the preview; a provider without it leaves them zero. The core
// PaymentProvider is unchanged.
type InvoicePreviewer interface {
	PreviewInvoice(ctx context.Context, in InvoicePreviewInput) (InvoicePreview, error)
}

// InvoicePreviewInput names whose next invoice to preview: the provider customer
// and, for a subscription's invoice, the provider subscription.
type InvoicePreviewInput struct {
	CustomerRef     string
	SubscriptionRef string
}

// InvoicePreview is a previewed invoice's amounts in minor units: SubtotalCents
// before any discount or tax, and every discount it takes off, one entry per
// discount with the provider coupon it applies and the amount it takes.
type InvoicePreview struct {
	SubtotalCents int64
	Discounts     []InvoiceDiscount
}

// InvoiceDiscount is one discount on a previewed invoice: the provider coupon
// reference it applies (a Discount's DiscountID) and the minor units it takes
// off the invoice.
type InvoiceDiscount struct {
	CouponRef   string
	AmountCents int64
}

// discountAmounts answers what the preview p says the coupon couponRef takes off
// the invoice, the sum of its entries, and the subtotal after every discount the
// invoice carries, with ok false when either falls outside [0, MaxInt32]: the
// contract's two fields ApplyDiscountResult fills are int32, and a number cut to
// fit would be a wrong amount where the caller reads money.
func discountAmounts(p InvoicePreview, couponRef string) (applied, newSubtotal int32, ok bool) {
	var mine, all int64
	for _, d := range p.Discounts {
		if d.AmountCents < 0 {
			return 0, 0, false
		}
		all += d.AmountCents
		if d.CouponRef == couponRef {
			mine += d.AmountCents
		}
	}
	after := p.SubtotalCents - all
	if mine > math.MaxInt32 || after < 0 || after > math.MaxInt32 {
		return 0, 0, false
	}
	return int32(mine), int32(after), true
}
