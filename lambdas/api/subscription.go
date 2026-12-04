package main

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"google.golang.org/api/androidpublisher/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"appstarter/api/middleware"
)

// The app is sold as one subscription product (one or more base plans, each with an
// optional free-trial offer), and Google Play runs all of it. Nothing here decides how long a trial lasts or when a payment is due — Play
// does, and this file is the record of what it last said.
//
// The states are Play's own with its SUBSCRIPTION_STATE_ prefix trimmed, so a row in
// DynamoDB can be read against Play's documentation without a translation table.
const (
	storePlay = "play"

	playStatePrefix    = "SUBSCRIPTION_STATE_"
	playAcknowledged   = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
	playPackageEnv     = "PLAY_PACKAGE_NAME"
	playCredentialsEnv = "PLAY_SERVICE_ACCOUNT_JSON"
	playRTDNSecretEnv  = "PLAY_RTDN_SECRET"

	// Reused as the Play credential when PLAY_SERVICE_ACCOUNT_JSON is unset; see
	// initPlayClient for why two service account keys do not fit side by side.
	firebaseCredentialsEnv = "FIREBASE_SERVICE_ACCOUNT_JSON"

	subStateActive   = "ACTIVE"
	subStateCanceled = "CANCELED"
	subStateGrace    = "IN_GRACE_PERIOD"

	// subStateNone is not one of Play's. It is what the client is told when the user has
	// never subscribed, so "no row at all" and "a row that lapsed" read the same way.
	subStateNone = "NONE"
)

// entitledStates are the states in which Play is still honouring the purchase.
//
// CANCELED belongs here and its absence would be a bug: cancelling stops the renewal, it
// does not end the period already paid for. Someone who cancels early in the trial
// keeps the app until it ends — exactly what they were promised when they were told they
// could cancel any time before being charged. Every other state Play reports (ON_HOLD,
// PAUSED, PENDING, EXPIRED) means access is suspended or was never granted.
var entitledStates = map[string]bool{
	subStateActive:   true,
	subStateCanceled: true,
	subStateGrace:    true,
}

// Subscription is the SUBSCRIPTION item as stored in DynamoDB — a cache of what Google
// Play last reported, written by POST /subscription/verify and by Play's Real-time
// Developer Notifications.
//
// purchaseToken is stored because every later call to Play needs it, and is never
// returned to the client: it is the credential that reads and acknowledges the purchase,
// and the client has no use for it coming back.
type Subscription struct {
	PK               string `json:"-" dynamodbav:"PK"`
	SK               string `json:"-" dynamodbav:"SK"`
	EntityType       string `json:"entityType" dynamodbav:"entityType"`
	Store            string `json:"store" dynamodbav:"store"`
	ProductID        string `json:"productId" dynamodbav:"productId"`
	BasePlanID       string `json:"basePlanId" dynamodbav:"basePlanId"`
	PurchaseToken    string `json:"-" dynamodbav:"purchaseToken"`
	Status           string `json:"status" dynamodbav:"status"`
	IsTrial          bool   `json:"isTrial" dynamodbav:"isTrial"`
	AutoRenewing     bool   `json:"autoRenewing" dynamodbav:"autoRenewing"`
	CurrentPeriodEnd string `json:"currentPeriodEnd" dynamodbav:"currentPeriodEnd"`
	Acknowledged     bool   `json:"-" dynamodbav:"acknowledged"`
	CreatedAt        string `json:"createdAt" dynamodbav:"createdAt"`
	UpdatedAt        string `json:"updatedAt" dynamodbav:"updatedAt"`
	IsActive         bool   `json:"isActive" dynamodbav:"isActive"`
	Version          int    `json:"version" dynamodbav:"version"`
}

// hasAccess reports whether the app should be unlocked. Safe on a nil receiver, because
// "this user has never subscribed" is the commonest way to be asked.
//
// The expiry is the authority and the status only narrows it. Play keeps reporting an
// expiry for a subscription it has stopped honouring, so both halves are needed: the
// status rules out the suspended states, and the expiry decides the rest.
func (s *Subscription) hasAccess(now time.Time) bool {
	if s == nil || !s.IsActive || !entitledStates[s.Status] {
		return false
	}

	end, err := time.Parse(time.RFC3339, s.CurrentPeriodEnd)
	if err != nil {
		// Our own bad write rather than anything the user did. Logged loudly because it
		// locks a paying user out until the next notification overwrites the row.
		log.Printf("level=error msg=%q currentPeriodEnd=%q",
			"subscription has an unparseable expiry", s.CurrentPeriodEnd)
		return false
	}
	return now.Before(end)
}

// Complimentary is the COMPLIMENTARY item: the app granted with no purchase behind it, for
// testers, friends of the product and support cases. Nothing in the API writes it; it is
// put by hand (see the README), and deleting it or setting isActive=false revokes it.
//
// It is a separate item rather than a hand-made SUBSCRIPTION row because that row mirrors
// Play and is overwritten whenever Play speaks: a grant stored there would last only until
// the user's first purchase, and be lost for good when that purchase later lapsed.
//
// It lives under the user's partition, so deleting the account deletes the grant with it.
// It is keyed by uid rather than email for the same reason the gate never trusts an email:
// email/password sign-up does not verify the address, so anyone could register one that
// was on a list of emails.
type Complimentary struct {
	PK         string `json:"-" dynamodbav:"PK"`
	SK         string `json:"-" dynamodbav:"SK"`
	EntityType string `json:"entityType" dynamodbav:"entityType"`
	Email      string `json:"email" dynamodbav:"email"`
	Note       string `json:"note" dynamodbav:"note"`
	CreatedAt  string `json:"createdAt" dynamodbav:"createdAt"`
	UpdatedAt  string `json:"updatedAt" dynamodbav:"updatedAt"`
	IsActive   bool   `json:"isActive" dynamodbav:"isActive"`
	Version    int    `json:"version" dynamodbav:"version"`
}

// getComplimentary returns nil (with no error) when the user has no grant, or had one
// that was revoked.
func getComplimentary(ctx context.Context, uid string) (*Complimentary, error) {
	output, err := db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(tableName),
		Key:       complimentaryKey(uid),
	})
	if err != nil {
		return nil, err
	}
	if output.Item == nil {
		return nil, nil
	}

	var grant Complimentary
	if err := attributevalue.UnmarshalMap(output.Item, &grant); err != nil {
		return nil, err
	}
	if !grant.IsActive {
		return nil, nil
	}
	return &grant, nil
}

// complimentaryAccess reports whether a grant is what unlocks the app. The grant is only
// read when the subscription does not already grant access, so a paying user never costs
// the second read.
func complimentaryAccess(ctx context.Context, uid string, subscription *Subscription, now time.Time) (bool, error) {
	if subscription.hasAccess(now) {
		return false, nil
	}

	grant, err := getComplimentary(ctx, uid)
	if err != nil {
		return false, err
	}
	return grant != nil, nil
}

// subscriptionView is the client-facing shape, shared by GET /me, GET /subscription and
// POST /subscription/verify so the three can never drift apart.
//
// A grant only changes hasAccess. Everything else still describes the Play subscription,
// or its absence, because that is what the settings card shows.
func subscriptionView(subscription *Subscription, complimentary bool, now time.Time) map[string]interface{} {
	if subscription == nil {
		return map[string]interface{}{
			"status":        subStateNone,
			"hasAccess":     complimentary,
			"complimentary": complimentary,
		}
	}

	return map[string]interface{}{
		"status":           subscription.Status,
		"hasAccess":        complimentary || subscription.hasAccess(now),
		"complimentary":    complimentary,
		"isTrial":          subscription.IsTrial,
		"autoRenewing":     subscription.AutoRenewing,
		"currentPeriodEnd": subscription.CurrentPeriodEnd,
		"productId":        subscription.ProductID,
		"basePlanId":       subscription.BasePlanID,
	}
}

// ---------------------------------------------------------------------------
// Google Play
// ---------------------------------------------------------------------------

// playPurchase is the slice of Play's SubscriptionPurchaseV2 this service keeps.
type playPurchase struct {
	ProductID       string
	BasePlanID      string
	Status          string
	IsTrial         bool
	AutoRenewing    bool
	ExpiryTime      time.Time
	Acknowledged    bool
	ExternalAccount string
}

// playStore is the part of the Google Play Developer API this service uses, behind an
// interface so handler tests never reach the network — the same reason deleteAuthUser is
// a variable rather than a direct call.
type playStore interface {
	get(ctx context.Context, purchaseToken string) (*playPurchase, error)
	acknowledge(ctx context.Context, productID, purchaseToken string) error
}

var playClient playStore

type androidPublisher struct {
	service     *androidpublisher.Service
	packageName string
}

// initPlayClient wires up the Android Publisher API from a service account key.
//
// The credential falls back to the Firebase one, and that is not laziness: Lambda caps
// every environment variable it holds at 4 KB combined, and a service account JSON is
// most of 2 KB, so two of them do not fit. A single Google service account can hold both
// roles — it is a normal GCP service account, and Play Console can invite its address
// under Users and permissions — which keeps the deployment inside the limit.
//
// Giving Play its own key is the better split when it matters, and needs the credential
// moved out of the environment and into Secrets Manager or SSM first. Setting
// PLAY_SERVICE_ACCOUNT_JSON is what switches to it, so nothing here has to change.
//
// Returning an error rather than exiting is deliberate too: the same binary can also run
// as a scheduled job (see Dispatch), or locally before billing is set up, and taking
// those down over a billing credential they do not use would be the wrong trade.
// main logs the failure instead, and the handlers that need it answer 500.
func initPlayClient(ctx context.Context) error {
	packageName := os.Getenv(playPackageEnv)
	if packageName == "" {
		return fmt.Errorf("%s is not set", playPackageEnv)
	}

	credentials := os.Getenv(playCredentialsEnv)
	if credentials == "" {
		credentials = os.Getenv(firebaseCredentialsEnv)
		if credentials == "" {
			return fmt.Errorf("neither %s nor %s is set", playCredentialsEnv, firebaseCredentialsEnv)
		}
		log.Printf("level=info msg=%q",
			"using the Firebase service account for Google Play; set "+playCredentialsEnv+" to separate them")
	}

	service, err := androidpublisher.NewService(ctx,
		option.WithCredentialsJSON([]byte(credentials)),
		option.WithScopes(androidpublisher.AndroidpublisherScope))
	if err != nil {
		return err
	}

	playClient = &androidPublisher{service: service, packageName: packageName}
	return nil
}

func (a *androidPublisher) get(ctx context.Context, purchaseToken string) (*playPurchase, error) {
	purchase, err := a.service.Purchases.Subscriptionsv2.
		Get(a.packageName, purchaseToken).
		Context(ctx).
		Do()
	if err != nil {
		return nil, err
	}
	return fromSubscriptionPurchaseV2(purchase)
}

// acknowledge tells Play the purchase has been delivered. Google automatically refunds a
// subscription that has not been acknowledged within three days, so this is not
// bookkeeping — an unacknowledged purchase becomes a reversed one.
//
// The v2 API reads a purchase but cannot acknowledge it; that is still the v1 endpoint,
// which is why this one needs the product id as well as the token.
func (a *androidPublisher) acknowledge(ctx context.Context, productID, purchaseToken string) error {
	err := a.service.Purchases.Subscriptions.
		Acknowledge(a.packageName, productID, purchaseToken,
			&androidpublisher.SubscriptionPurchasesAcknowledgeRequest{}).
		Context(ctx).
		Do()
	return err
}

// fromSubscriptionPurchaseV2 maps Play's response onto the fields this service stores.
// Kept apart from the API call so it can be tested against recorded payloads.
func fromSubscriptionPurchaseV2(purchase *androidpublisher.SubscriptionPurchaseV2) (*playPurchase, error) {
	if purchase == nil {
		return nil, errors.New("empty purchase")
	}

	// The plan the user is on — expiry, renewal and the offer they bought — lives on the
	// line item rather than on the purchase. A subscription carries one for the current
	// plan; a mid-period plan change appends the new one, so the last is the live one.
	if len(purchase.LineItems) == 0 {
		return nil, errors.New("purchase has no line items")
	}
	item := purchase.LineItems[len(purchase.LineItems)-1]

	expiry, err := time.Parse(time.RFC3339, item.ExpiryTime)
	if err != nil {
		return nil, fmt.Errorf("parse expiryTime %q: %w", item.ExpiryTime, err)
	}

	result := &playPurchase{
		ProductID:    item.ProductId,
		Status:       strings.TrimPrefix(purchase.SubscriptionState, playStatePrefix),
		ExpiryTime:   expiry,
		AutoRenewing: item.AutoRenewingPlan != nil && item.AutoRenewingPlan.AutoRenewEnabled,
		Acknowledged: purchase.AcknowledgementState == playAcknowledged,
	}

	// offerDetails answers two different questions. basePlanId is which plan the user is
	// on — e.g. monthly or annual — which the app uses to name it rather than inferring it from
	// the renewal date.
	//
	// offerId answers whether they are in the trial, and only indirectly: Play reports
	// which offer was applied, not what kind it was. The boilerplate assumes each base
	// plan carries at most one offer, the free trial, so an offer id being present is what
	// identifies a trial. Adding a second offer in Play Console (a win-back, a discount) would make
	// this wrong, and would mean matching the trial offer by id instead.
	if item.OfferDetails != nil {
		result.BasePlanID = item.OfferDetails.BasePlanId
		result.IsTrial = item.OfferDetails.OfferId != ""
	}

	if purchase.ExternalAccountIdentifiers != nil {
		result.ExternalAccount = purchase.ExternalAccountIdentifiers.ObfuscatedExternalAccountId
	}

	return result, nil
}

// playNotFound reports whether Play rejected the token as unknown, which means the client
// sent something that was never a purchase rather than that anything here broke.
func playNotFound(err error) bool {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == http.StatusNotFound
	}
	return false
}

// ---------------------------------------------------------------------------
// Storage
// ---------------------------------------------------------------------------

// getSubscription returns nil (with no error) when the user has never subscribed.
func getSubscription(ctx context.Context, uid string) (*Subscription, error) {
	output, err := db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(tableName),
		Key:       subscriptionKey(uid),
	})
	if err != nil {
		return nil, err
	}
	if output.Item == nil {
		return nil, nil
	}

	var subscription Subscription
	if err := attributevalue.UnmarshalMap(output.Item, &subscription); err != nil {
		return nil, err
	}
	return &subscription, nil
}

// applyPurchase acknowledges the purchase if Play is still waiting for it, then records
// what Play reported. Shared by the verify endpoint and the webhook so a renewal and a
// first purchase are written exactly the same way.
//
// The acknowledgement goes first because of the three-day refund clock: a failure to
// write can be retried all day, but an unacknowledged purchase silently reverses. A
// failed acknowledgement is logged rather than returned, so a blip talking to Google
// cannot cost a paying user their access; the client re-verifies whatever purchase it
// still holds on its next launch, which closes the gap well inside three days.
func applyPurchase(ctx context.Context, uid, purchaseToken string, purchase *playPurchase) (*Subscription, error) {
	if !purchase.Acknowledged {
		if err := playClient.acknowledge(ctx, purchase.ProductID, purchaseToken); err != nil {
			log.Printf("level=error msg=%q uid=%s err=%q",
				"could not acknowledge Play purchase; it will be refunded if this is not retried within three days",
				uid, err.Error())
		} else {
			purchase.Acknowledged = true
		}
	}

	existing, err := getSubscription(ctx, uid)
	if err != nil {
		return nil, fmt.Errorf("get subscription: %w", err)
	}

	now := nowStamp()
	subscription := Subscription{
		PK:               userPK(uid),
		SK:               subscriptionSK,
		EntityType:       "subscription",
		Store:            storePlay,
		ProductID:        purchase.ProductID,
		BasePlanID:       purchase.BasePlanID,
		PurchaseToken:    purchaseToken,
		Status:           purchase.Status,
		IsTrial:          purchase.IsTrial,
		AutoRenewing:     purchase.AutoRenewing,
		CurrentPeriodEnd: purchase.ExpiryTime.UTC().Format(time.RFC3339),
		Acknowledged:     purchase.Acknowledged,
		CreatedAt:        now,
		UpdatedAt:        now,
		IsActive:         true,
		Version:          1,
	}
	if existing != nil {
		subscription.CreatedAt = existing.CreatedAt
		subscription.Version = existing.Version + 1
	}

	item, err := attributevalue.MarshalMap(subscription)
	if err != nil {
		return nil, fmt.Errorf("marshal subscription: %w", err)
	}

	// An unconditional put: this row is a mirror of Play's state, and Play is always
	// more current than whatever is stored here.
	_, err = db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{{
			Put: &types.Put{
				TableName: aws.String(tableName),
				Item:      item,
			},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("put subscription: %w", err)
	}

	return &subscription, nil
}

// requireSubscription is the entitlement gate the router applies to every paid route.
//
// It costs one GetItem against the partition the request was going to read anyway, which
// is cheap enough to run per request and is the only place the check can be trusted:
// GET /me tells the client where it stands, but nothing the client sends is allowed to
// decide this.
func requireSubscription(ctx context.Context, uid string) error {
	now := time.Now()

	subscription, err := getSubscription(ctx, uid)
	if err != nil {
		return middleware.Internal(fmt.Errorf("get subscription: %w", err))
	}
	if subscription.hasAccess(now) {
		return nil
	}

	complimentary, err := complimentaryAccess(ctx, uid, subscription, now)
	if err != nil {
		return middleware.Internal(fmt.Errorf("get complimentary: %w", err))
	}
	if !complimentary {
		return middleware.PaymentRequired("an active subscription is required")
	}
	return nil
}

// requireAccess applies a route's billing rule to the signed-in caller.
//
// The onboarding case is the only interesting one: the wizard writes the profile and the
// preferences before the user has been asked to pay, so those routes have to work unpaid
// — but only until the wizard is finished. After that they are ordinary writes, and
// letting a lapsed subscriber keep using them would turn every onboarding route into a
// free side door into the app.
func requireAccess(ctx context.Context, level access, uid string) error {
	switch level {
	case accessPublic, accessSignedIn:
		return nil
	case accessOnboarding:
		initialized, err := profileInitialized(ctx, uid)
		if err != nil {
			return err
		}
		if !initialized {
			return nil
		}
	}
	return requireSubscription(ctx, uid)
}

func profileInitialized(ctx context.Context, uid string) (bool, error) {
	profile, err := getProfile(ctx, uid)
	if err != nil {
		return false, middleware.Internal(fmt.Errorf("get profile: %w", err))
	}
	return profile != nil && profile.InitializationStep >= stepCompleted, nil
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// handleGetSubscription reports the stored state. It does not call Play: the row is kept
// current by the webhook, and making every settings-screen visit wait on Google would
// trade a reliable read for a slow one.
func handleGetSubscription(ctx context.Context, rc requestContext) (int, interface{}, error) {
	now := time.Now()

	subscription, err := getSubscription(ctx, rc.UID)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get subscription: %w", err))
	}

	complimentary, err := complimentaryAccess(ctx, rc.UID, subscription, now)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get complimentary: %w", err))
	}

	return http.StatusOK, map[string]interface{}{
		"subscription": subscriptionView(subscription, complimentary, now),
	}, nil
}

type verifyPurchaseRequest struct {
	PurchaseToken string `json:"purchaseToken"`
}

// handleVerifyPurchase turns a purchase token the client got from Play Billing into an
// entitlement, after asking Google what that token actually is.
//
// Verifying server-side rather than trusting the client is the whole point: the token is
// the only thing the app is allowed to assert, and everything that follows — product,
// state, expiry, whose purchase it is — comes from Play.
func handleVerifyPurchase(ctx context.Context, rc requestContext) (int, interface{}, error) {
	var request verifyPurchaseRequest
	if err := json.Unmarshal([]byte(rc.Body), &request); err != nil {
		return 0, nil, middleware.BadRequest("invalid request body")
	}

	purchaseToken := strings.TrimSpace(request.PurchaseToken)
	if purchaseToken == "" {
		return 0, nil, middleware.BadRequest("purchaseToken is required")
	}
	if playClient == nil {
		return 0, nil, middleware.Internal(errors.New("play client is not configured"))
	}

	purchase, err := playClient.get(ctx, purchaseToken)
	if err != nil {
		if playNotFound(err) {
			return 0, nil, middleware.BadRequest("purchase token is not recognised by Google Play")
		}
		return 0, nil, middleware.Internal(fmt.Errorf("get play purchase: %w", err))
	}

	// The client stamps the Firebase uid onto the purchase as its obfuscated account id,
	// and Play hands it back here. Requiring it to match is what stops one account's
	// purchase unlocking another's: a token lifted from somewhere else still carries the
	// uid it was bought under, so it can only ever unlock that user.
	if purchase.ExternalAccount != rc.UID {
		return 0, nil, middleware.Forbidden("this purchase belongs to a different account")
	}

	subscription, err := applyPurchase(ctx, rc.UID, purchaseToken, purchase)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("apply purchase: %w", err))
	}

	now := time.Now()
	complimentary, err := complimentaryAccess(ctx, rc.UID, subscription, now)
	if err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("get complimentary: %w", err))
	}

	return http.StatusOK, map[string]interface{}{
		"subscription": subscriptionView(subscription, complimentary, now),
	}, nil
}

// pubSubPush is the envelope Google Pub/Sub wraps a push delivery in. The notification
// itself is base64 inside message.data.
type pubSubPush struct {
	Message struct {
		Data      string `json:"data"`
		MessageID string `json:"messageId"`
	} `json:"message"`
}

// developerNotification is Play's Real-time Developer Notification payload. Only the
// subscription half is acted on; voided purchases and one-time products are ignored
// until the app sells something other than a subscription, and a test notification is Play Console checking the plumbing.
type developerNotification struct {
	PackageName              string `json:"packageName"`
	SubscriptionNotification *struct {
		NotificationType int    `json:"notificationType"`
		PurchaseToken    string `json:"purchaseToken"`
		SubscriptionID   string `json:"subscriptionId"`
	} `json:"subscriptionNotification"`
	TestNotification *struct {
		Version string `json:"version"`
	} `json:"testNotification"`
}

// handlePlayNotification keeps the stored entitlement in step with Play without the app
// being involved — renewals, cancellations, grace periods, holds and refunds all arrive
// here, most of them while the user is nowhere near their phone.
//
// The route is unauthenticated because Google is calling it, so it is guarded by a shared
// secret in the query string instead — the verification token Pub/Sub is configured to
// append to the push endpoint.
//
// Almost everything returns 200. Pub/Sub retries anything that is not, with backoff, for
// days, so only a failure a retry could actually fix is reported as one: a malformed
// payload or a purchase that maps to no user will fail identically every time and is
// logged and swallowed rather than left to loop.
func handlePlayNotification(ctx context.Context, rc requestContext) (int, interface{}, error) {
	secret := os.Getenv(playRTDNSecretEnv)
	if secret == "" {
		return 0, nil, middleware.Internal(fmt.Errorf("%s is not set", playRTDNSecretEnv))
	}
	if subtle.ConstantTimeCompare([]byte(rc.Query["token"]), []byte(secret)) != 1 {
		return 0, nil, middleware.Unauthorized(errors.New("bad or missing RTDN verification token"))
	}

	var push pubSubPush
	if err := json.Unmarshal([]byte(rc.Body), &push); err != nil {
		log.Printf("level=warn msg=%q err=%q", "unparseable Pub/Sub envelope", err.Error())
		return http.StatusOK, map[string]string{"status": "ignored"}, nil
	}

	payload, err := base64.StdEncoding.DecodeString(push.Message.Data)
	if err != nil {
		log.Printf("level=warn msg=%q err=%q", "RTDN data is not base64", err.Error())
		return http.StatusOK, map[string]string{"status": "ignored"}, nil
	}

	var notification developerNotification
	if err := json.Unmarshal(payload, &notification); err != nil {
		log.Printf("level=warn msg=%q err=%q", "unparseable developer notification", err.Error())
		return http.StatusOK, map[string]string{"status": "ignored"}, nil
	}

	if notification.TestNotification != nil {
		log.Printf("level=info msg=%q", "received Play test notification")
		return http.StatusOK, map[string]string{"status": "ok"}, nil
	}
	if notification.SubscriptionNotification == nil {
		return http.StatusOK, map[string]string{"status": "ignored"}, nil
	}
	if playClient == nil {
		// Worth a retry: the credential may be back by the time Pub/Sub tries again.
		return 0, nil, middleware.Internal(errors.New("play client is not configured"))
	}

	purchaseToken := notification.SubscriptionNotification.PurchaseToken
	purchase, err := playClient.get(ctx, purchaseToken)
	if err != nil {
		if playNotFound(err) {
			log.Printf("level=warn msg=%q type=%d",
				"Play does not recognise the token in its own notification",
				notification.SubscriptionNotification.NotificationType)
			return http.StatusOK, map[string]string{"status": "ignored"}, nil
		}
		return 0, nil, middleware.Internal(fmt.Errorf("get play purchase: %w", err))
	}

	// The notification carries no identity, so the obfuscated account id set at purchase
	// time is the only thread back to a user. A purchase made without one cannot be
	// attributed to anybody and is dropped — which is why the client must always set it.
	uid := purchase.ExternalAccount
	if uid == "" {
		log.Printf("level=warn msg=%q type=%d",
			"Play notification for a purchase with no external account id",
			notification.SubscriptionNotification.NotificationType)
		return http.StatusOK, map[string]string{"status": "ignored"}, nil
	}

	if _, err := applyPurchase(ctx, uid, purchaseToken, purchase); err != nil {
		return 0, nil, middleware.Internal(fmt.Errorf("apply purchase: %w", err))
	}

	log.Printf("level=info msg=%q type=%d uid=%s state=%s",
		"applied Play notification",
		notification.SubscriptionNotification.NotificationType, uid, purchase.Status)

	return http.StatusOK, map[string]string{"status": "ok"}, nil
}
