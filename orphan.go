package billing

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// SubscriptionRefunder is an OPTIONAL PaymentProvider extension that refunds
// every payment the provider took for a subscription's invoices and answers the
// minor units it refunded, 0 when the subscription was never paid for. A payment
// already refunded is not refunded again, so a repeated call refunds nothing
// more. Service type-asserts on it after cancelling a provider subscription it
// refused to record (refuseCreated), so the customer gets back what the provider
// charged for a subscription no reader of the store knows; the core
// PaymentProvider is unchanged.
type SubscriptionRefunder interface {
	RefundSubscription(ctx context.Context, providerRef string) (refundedCents int64, err error)
}

// SubscriptionLister is an OPTIONAL PaymentProvider extension that answers every
// subscription the provider holds that is not cancelled and was created before
// createdBefore, each with its provider customer. Service.SweepOrphanSubscriptions
// type-asserts on it and answers ErrProviderUnsupported when the wired provider
// does not implement it; the core PaymentProvider is unchanged.
type SubscriptionLister interface {
	ListSubscriptions(ctx context.Context, createdBefore time.Time) ([]ProviderSubscription, error)
}

// ProviderSubscription is one subscription as the provider lists it: its
// reference, its customer's provider reference, its status and the instant the
// provider created it. SweepOrphanSubscriptions reads the customer reference to
// find the billing customer and the reference to find that customer's row.
type ProviderSubscription struct {
	ProviderRef string
	CustomerRef string
	Status      string
	CreatedAt   time.Time
}

// OrphanSweep is what one SweepOrphanSubscriptions found. Checked counts the
// provider subscriptions it judged; Cancelled names each one it cancelled for
// having no row, and RefundedCents is what the provider refunded for them;
// Foreign counts the subscriptions whose provider customer is no billing
// customer, which it leaves alone.
type OrphanSweep struct {
	Checked       int
	Cancelled     []string
	RefundedCents int64
	Foreign       int
}

// terminalStatuses are the provider statuses that bill nothing more and cannot
// be cancelled again; SweepOrphanSubscriptions passes over them.
var terminalStatuses = map[string]bool{"canceled": true, "incomplete_expired": true}

// refuseCreated answers refusal for a provider subscription the provider has
// already created, after undoing that subscription at the provider unless the
// partition holds a row for it: it is cancelled at once (not at period end), and
// once cancelled the payments taken for it are refunded through
// SubscriptionRefunder. The answer wraps refusal and names the provider
// reference, so errors.Is(answer, refusal) holds and the reference reaches the
// caller: with what was refunded when the undoing took, else joined with what
// it met, a cancel the provider refused, a refund it refused, or
// ErrProviderUnsupported when the provider cannot refund here.
// Subscribe and SubscribeItems call it for an answer they refuse to store
// (a status outside ValidSubscriptionStatus, items the catalog cannot name),
// because the provider bills a subscription from its creation and the store,
// webhook appliers and plan readers never learn of one with no row. A row
// holding the reference is a subscription this store records, which the
// refusal of a later answer for it must not cancel.
func (s *Service) refuseCreated(ctx context.Context, partition, customerID, providerRef string, refusal error) error {
	if providerRef == "" {
		return refusal
	}
	if row, err := s.storedSubscription(ctx, partition, customerID, providerRef); err != nil {
		return errors.Join(refusal, fmt.Errorf("billing: provider subscription %s left as created: %w", providerRef, err))
	} else if row != nil {
		return refusal
	}
	n, _, err := s.undoProviderSubscription(ctx, providerRef)
	if err != nil {
		return errors.Join(refusal, err)
	}
	return fmt.Errorf("%w; provider subscription %s cancelled at once, %d minor units refunded", refusal, providerRef, n)
}

// undoProviderSubscription cancels the provider subscription providerRef at once
// and, once it is cancelled, refunds what the provider took for it, answering the
// minor units refunded and whether the cancel took. A cancel the provider
// refuses stops there, so no payment is refunded for a subscription still
// billing; a provider without SubscriptionRefunder answers ErrProviderUnsupported
// after the cancel. refuseCreated and SweepOrphanSubscriptions call it for a
// subscription the store holds no row for.
func (s *Service) undoProviderSubscription(ctx context.Context, providerRef string) (refunded int64, cancelled bool, err error) {
	if _, err := s.provider.CancelSubscription(ctx, providerRef, false); err != nil {
		return 0, false, fmt.Errorf("billing: cancel provider subscription %s: %w", providerRef, err)
	}
	r, ok := s.provider.(SubscriptionRefunder)
	if !ok {
		return 0, true, fmt.Errorf("billing: provider subscription %s cancelled, its payments not refunded: %w", providerRef, ErrProviderUnsupported)
	}
	n, err := r.RefundSubscription(ctx, providerRef)
	if err != nil {
		return n, true, fmt.Errorf("billing: provider subscription %s cancelled, refund: %w", providerRef, err)
	}
	return n, true, nil
}

// SweepOrphanSubscriptions cancels, and refunds, every provider subscription
// created before createdBefore that its billing customer holds no row for. It
// reads the provider's subscriptions through SubscriptionLister
// (ErrProviderUnsupported without one), finds each one's customer by provider
// reference (Store.GetCustomerByProviderRef) and looks for the row holding the
// subscription's reference among that customer's rows in its partition; one with
// no row is undone as refuseCreated undoes a refused answer. A subscription in a
// terminal status bills nothing more and is passed over, and one whose provider
// customer is no billing customer is counted as Foreign and left alone: billing
// creates subscriptions only for its own customers. createdBefore is the caller's
// bound on how new a subscription may be: one created more recently may still be
// a create whose row is being written, or one the provider answers again to a
// retried create's key, which SubscribeItems would then store. A failure on one
// subscription does not stop the others; the answer joins every failure, each
// naming its subscription. The billing host's orphan sweep driver calls it.
func (s *Service) SweepOrphanSubscriptions(ctx context.Context, createdBefore time.Time) (OrphanSweep, error) {
	lister, ok := s.provider.(SubscriptionLister)
	if !ok {
		return OrphanSweep{}, ErrProviderUnsupported
	}
	subs, err := lister.ListSubscriptions(ctx, createdBefore)
	if err != nil {
		return OrphanSweep{}, err
	}
	var out OrphanSweep
	var errs []error
	for _, ps := range subs {
		if ps.ProviderRef == "" || terminalStatuses[ps.Status] || !ps.CreatedAt.Before(createdBefore) {
			continue
		}
		out.Checked++
		if ps.CustomerRef == "" {
			out.Foreign++
			continue
		}
		cust, err := s.store.GetCustomerByProviderRef(ctx, ps.CustomerRef)
		if errors.Is(err, ErrNotFound) {
			out.Foreign++
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("billing: provider subscription %s: customer: %w", ps.ProviderRef, err))
			continue
		}
		row, err := s.storedSubscription(ctx, cust.Partition, cust.ID, ps.ProviderRef)
		if err != nil {
			errs = append(errs, fmt.Errorf("billing: provider subscription %s: rows: %w", ps.ProviderRef, err))
			continue
		}
		if row != nil {
			continue
		}
		n, cancelled, err := s.undoProviderSubscription(ctx, ps.ProviderRef)
		out.RefundedCents += n
		if cancelled {
			out.Cancelled = append(out.Cancelled, ps.ProviderRef)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}
