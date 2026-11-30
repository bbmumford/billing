package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// undoingProvider is the itemsCreatingProvider with the optional
// SubscriptionRefunder and SubscriptionLister surfaces: it records every refund
// it is asked for, answering refundCents per subscription, and lists the
// subscriptions a test sets. Each call is written to calls in order, the
// cancels the embedded fakeProvider records included, so a test reads the order
// the provider was asked in.
type undoingProvider struct {
	itemsCreatingProvider
	refunds     []string
	refundCents int64
	refundErr   error
	listed      []ProviderSubscription
	listBefore  []time.Time
	calls       []string
}

func (p *undoingProvider) CreateSubscription(ctx context.Context, in SubscriptionInput) (SubscriptionResult, error) {
	p.subs++
	return p.answer, p.err
}

func (p *undoingProvider) CancelSubscription(ctx context.Context, providerRef string, atPeriodEnd bool) (CancelResult, error) {
	p.calls = append(p.calls, "cancel "+providerRef)
	return p.fakeProvider.CancelSubscription(ctx, providerRef, atPeriodEnd)
}

func (p *undoingProvider) RefundSubscription(_ context.Context, providerRef string) (int64, error) {
	p.calls = append(p.calls, "refund "+providerRef)
	p.refunds = append(p.refunds, providerRef)
	if p.refundErr != nil {
		return 0, p.refundErr
	}
	return p.refundCents, nil
}

func (p *undoingProvider) ListSubscriptions(_ context.Context, createdBefore time.Time) ([]ProviderSubscription, error) {
	p.listBefore = append(p.listBefore, createdBefore)
	return p.listed, nil
}

// cancelledAtOnce fails the test unless the provider was asked for exactly one
// cancel, of ref and at once rather than at period end.
func cancelledAtOnce(t *testing.T, cancels []cancelCall, ref string) {
	t.Helper()
	if len(cancels) != 1 || cancels[0] != (cancelCall{providerRef: ref}) {
		t.Fatalf("cancels = %+v, want one immediate cancel of %s", cancels, ref)
	}
}

// A provider answer SubscribeItems refuses to store comes after the provider
// created the subscription: that subscription is cancelled at once and then its
// payments are refunded, the refusal still answers errors.Is, the answer names
// the provider reference, and no row is written. Both refusals after the create
// are undone: a status outside the set and items the catalog cannot name.
func TestService_SubscribeItemsUndoesAProviderSubscriptionItRefuses(t *testing.T) {
	asked := []SubscriptionItem{{PriceID: "p_plan", Quantity: 1}, {PriceID: "p_addon", Quantity: 3}}
	for name, tc := range map[string]struct {
		answer SubscriptionResult
		want   error
	}{
		"a status outside the set": {SubscriptionResult{ProviderRef: "sub_new", Status: "suspended"}, ErrInvalidSubscriptionStatus},
		"a price nobody asked for": {SubscriptionResult{ProviderRef: "sub_new", Status: "active",
			Items: []SubscriptionItem{{PriceRef: "price_plan", Quantity: 1}, {PriceRef: "price_other", Quantity: 3}}}, ErrProviderItemsUnresolved},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, store Store) {
				catalogWithTwoPrices(t, store)
				prov := &undoingProvider{refundCents: 1500}
				prov.answer = tc.answer
				_, _, err := newService(t, store, prov).SubscribeItems(ctx, "acme", "c2", "cus_2", asked, "", "")
				if !errors.Is(err, tc.want) {
					t.Fatalf("SubscribeItems = %v, want %v", err, tc.want)
				}
				if err == nil || !strings.Contains(err.Error(), "sub_new") {
					t.Fatalf("SubscribeItems = %v, want an answer naming the provider subscription sub_new", err)
				}
				cancelledAtOnce(t, prov.cancels, "sub_new")
				if strings.Join(prov.calls, ",") != "cancel sub_new,refund sub_new" {
					t.Fatalf("provider asked %v, want the cancel and then the refund of sub_new", prov.calls)
				}
				noSubscriptionFor(t, store, "acme", "c2")
			})
		})
	}
}

// Subscribe, the one-price create, undoes a status it refuses the same way.
func TestService_SubscribeUndoesAProviderSubscriptionItRefuses(t *testing.T) {
	eachStore(t, func(t *testing.T, store Store) {
		catalogWithTwoPrices(t, store)
		prov := &undoingProvider{}
		prov.answer = SubscriptionResult{ProviderRef: "sub_new", Status: "suspended"}
		_, err := newService(t, store, prov).Subscribe(ctx, "acme", "c2", "cus_2", "p_plan", "", 1, "", "")
		if !errors.Is(err, ErrInvalidSubscriptionStatus) {
			t.Fatalf("Subscribe = %v, want ErrInvalidSubscriptionStatus", err)
		}
		cancelledAtOnce(t, prov.cancels, "sub_new")
		if len(prov.refunds) != 1 || prov.refunds[0] != "sub_new" {
			t.Fatalf("refunds = %v, want sub_new refunded", prov.refunds)
		}
		noSubscriptionFor(t, store, "acme", "c2")
	})
}

// A cancel the provider refuses stops the undoing: nothing is refunded for a
// subscription still billing, and the answer carries the refusal and the
// provider's cancel error. A provider that cannot refund still cancels, and the
// answer says the payments were not refunded (ErrProviderUnsupported).
func TestService_SubscribeItemsUndoingStopsAtARefusedCancel(t *testing.T) {
	asked := []SubscriptionItem{{PriceID: "p_plan", Quantity: 1}}
	t.Run("cancel refused", func(t *testing.T) {
		eachStore(t, func(t *testing.T, store Store) {
			catalogWithTwoPrices(t, store)
			cancelErr := errors.New("provider down")
			prov := &undoingProvider{}
			prov.answer = SubscriptionResult{ProviderRef: "sub_new", Status: "suspended"}
			prov.cancelErr = cancelErr
			_, _, err := newService(t, store, prov).SubscribeItems(ctx, "acme", "c2", "cus_2", asked, "", "")
			if !errors.Is(err, ErrInvalidSubscriptionStatus) || !errors.Is(err, cancelErr) {
				t.Fatalf("SubscribeItems = %v, want the refusal joined with the cancel error", err)
			}
			if len(prov.refunds) != 0 {
				t.Fatalf("refunds = %v after a refused cancel, want none", prov.refunds)
			}
			noSubscriptionFor(t, store, "acme", "c2")
		})
	})
	t.Run("no refunder", func(t *testing.T) {
		eachStore(t, func(t *testing.T, store Store) {
			catalogWithTwoPrices(t, store)
			prov := &itemsCreatingProvider{answer: SubscriptionResult{ProviderRef: "sub_new", Status: "suspended"}}
			two := []SubscriptionItem{{PriceID: "p_plan", Quantity: 1}, {PriceID: "p_addon", Quantity: 3}}
			_, _, err := newService(t, store, prov).SubscribeItems(ctx, "acme", "c2", "cus_2", two, "", "")
			if !errors.Is(err, ErrInvalidSubscriptionStatus) || !errors.Is(err, ErrProviderUnsupported) {
				t.Fatalf("SubscribeItems = %v, want the refusal joined with ErrProviderUnsupported for the refund", err)
			}
			cancelledAtOnce(t, prov.cancels, "sub_new")
		})
	})
}

// A refused answer for a provider subscription the partition already records is
// not undone: the row is the store's, and a later answer refused for it must not
// cancel what the store holds.
func TestService_SubscribeItemsLeavesARecordedSubscriptionUncancelled(t *testing.T) {
	eachStore(t, func(t *testing.T, store Store) {
		catalogWithTwoPrices(t, store) // c1 holds sub_9
		prov := &undoingProvider{}
		prov.answer = SubscriptionResult{ProviderRef: "sub_9", Status: "suspended"}
		_, _, err := newService(t, store, prov).SubscribeItems(ctx, "acme", "c1", "cus_1", []SubscriptionItem{{PriceID: "p_plan", Quantity: 1}}, "", "")
		if !errors.Is(err, ErrInvalidSubscriptionStatus) {
			t.Fatalf("SubscribeItems = %v, want ErrInvalidSubscriptionStatus", err)
		}
		if len(prov.cancels) != 0 || len(prov.refunds) != 0 {
			t.Fatalf("cancels %+v, refunds %v: a recorded subscription was undone", prov.cancels, prov.refunds)
		}
	})
}

// The sweep cancels and refunds each provider subscription its billing customer
// holds no row for, created before the bound it is given; it leaves a recorded
// subscription, one created at or after the bound, one in a terminal status and
// one whose provider customer is no billing customer, counting the last as
// Foreign.
func TestService_SweepOrphanSubscriptionsUndoesEachSubscriptionWithNoRow(t *testing.T) {
	eachStore(t, func(t *testing.T, store Store) {
		cust := &Customer{Partition: "acme", UserID: "u1", ProviderRef: "cus_1"}
		if err := store.CreateCustomer(ctx, cust); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateSubscription(ctx, &Subscription{Partition: "acme", CustomerID: cust.ID, PriceID: "p", ProviderRef: "sub_kept", Status: "active", Quantity: 1}); err != nil {
			t.Fatal(err)
		}
		bound := time.Unix(5000, 0)
		old := bound.Add(-time.Hour)
		prov := &undoingProvider{refundCents: 700}
		prov.listed = []ProviderSubscription{
			{ProviderRef: "sub_kept", CustomerRef: "cus_1", Status: "active", CreatedAt: old},
			{ProviderRef: "sub_orphan", CustomerRef: "cus_1", Status: "active", CreatedAt: old},
			{ProviderRef: "sub_new", CustomerRef: "cus_1", Status: "active", CreatedAt: bound},
			{ProviderRef: "sub_done", CustomerRef: "cus_1", Status: "canceled", CreatedAt: old},
			{ProviderRef: "sub_gone", CustomerRef: "cus_1", Status: "incomplete_expired", CreatedAt: old},
			{ProviderRef: "sub_theirs", CustomerRef: "cus_other", Status: "active", CreatedAt: old},
		}
		got, err := newService(t, store, prov).SweepOrphanSubscriptions(ctx, bound)
		if err != nil {
			t.Fatalf("SweepOrphanSubscriptions: %v", err)
		}
		if len(prov.listBefore) != 1 || !prov.listBefore[0].Equal(bound) {
			t.Fatalf("listed before %v, want the bound %v", prov.listBefore, bound)
		}
		cancelledAtOnce(t, prov.cancels, "sub_orphan")
		if len(prov.refunds) != 1 || prov.refunds[0] != "sub_orphan" {
			t.Fatalf("refunds = %v, want sub_orphan alone", prov.refunds)
		}
		if got.Checked != 3 || got.Foreign != 1 || got.RefundedCents != 700 || len(got.Cancelled) != 1 || got.Cancelled[0] != "sub_orphan" {
			t.Fatalf("sweep = %+v, want 3 checked, 1 foreign, sub_orphan cancelled with 700 refunded", got)
		}
	})
}

// A cancel the provider refuses for one orphan is answered, naming it, and the
// sweep carries on to the next; the refused one is not counted as cancelled. A
// provider that lists nothing cannot be swept (ErrProviderUnsupported).
func TestService_SweepOrphanSubscriptionsCarriesOnPastAFailure(t *testing.T) {
	eachStore(t, func(t *testing.T, store Store) {
		cust := &Customer{Partition: "acme", UserID: "u1", ProviderRef: "cus_1"}
		if err := store.CreateCustomer(ctx, cust); err != nil {
			t.Fatal(err)
		}
		bound := time.Unix(5000, 0)
		prov := &undoingProvider{}
		prov.refundErr = errors.New("refund refused")
		prov.listed = []ProviderSubscription{
			{ProviderRef: "sub_a", CustomerRef: "cus_1", Status: "active", CreatedAt: bound.Add(-time.Hour)},
			{ProviderRef: "sub_b", CustomerRef: "cus_1", Status: "past_due", CreatedAt: bound.Add(-2 * time.Hour)},
		}
		got, err := newService(t, store, prov).SweepOrphanSubscriptions(ctx, bound)
		if !errors.Is(err, prov.refundErr) || !strings.Contains(err.Error(), "sub_a") || !strings.Contains(err.Error(), "sub_b") {
			t.Fatalf("SweepOrphanSubscriptions = %v, want both refusals, each naming its subscription", err)
		}
		if len(prov.cancels) != 2 || len(got.Cancelled) != 2 {
			t.Fatalf("cancels %+v, sweep %+v: want both orphans cancelled despite the refunds refused", prov.cancels, got)
		}

		prov.cancelErr = errors.New("cancel refused")
		prov.cancels, prov.refunds = nil, nil
		got, err = newService(t, store, prov).SweepOrphanSubscriptions(ctx, bound)
		if !errors.Is(err, prov.cancelErr) || len(got.Cancelled) != 0 || len(prov.refunds) != 0 || len(prov.cancels) != 2 {
			t.Fatalf("sweep %+v err %v, refunds %v: want both cancels tried, none counted, nothing refunded", got, err, prov.refunds)
		}
	})
	if _, err := newService(t, NewMemStore(), &fakeProvider{}).SweepOrphanSubscriptions(ctx, time.Unix(5000, 0)); !errors.Is(err, ErrProviderUnsupported) {
		t.Fatalf("SweepOrphanSubscriptions without a lister = %v, want ErrProviderUnsupported", err)
	}
}
