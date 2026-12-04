package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"google.golang.org/api/androidpublisher/v3"
	"google.golang.org/api/googleapi"

	"appstarter/api/middleware"
)

// fakePlay stands in for the Google Play Developer API.
type fakePlay struct {
	purchase *playPurchase
	getErr   error
	ackErr   error

	getTokens []string
	ackCalls  []string
}

func (f *fakePlay) get(_ context.Context, purchaseToken string) (*playPurchase, error) {
	f.getTokens = append(f.getTokens, purchaseToken)
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.purchase, nil
}

func (f *fakePlay) acknowledge(_ context.Context, productID, purchaseToken string) error {
	f.ackCalls = append(f.ackCalls, productID+" "+purchaseToken)
	return f.ackErr
}

func usePlayClient(t *testing.T, fake playStore) {
	t.Helper()

	original := playClient
	playClient = fake
	t.Cleanup(func() { playClient = original })
}

func livePurchase() *playPurchase {
	return &playPurchase{
		ProductID:       "appstarter_pro",
		Status:          subStateActive,
		IsTrial:         true,
		AutoRenewing:    true,
		ExpiryTime:      time.Now().Add(14 * 24 * time.Hour),
		ExternalAccount: "uid-1",
	}
}

// ---------------------------------------------------------------------------
// Entitlement
// ---------------------------------------------------------------------------

func TestHasAccess(t *testing.T) {
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)

	cases := map[string]struct {
		subscription *Subscription
		want         bool
	}{
		"never subscribed": {nil, false},
		"active": {
			&Subscription{IsActive: true, Status: subStateActive, CurrentPeriodEnd: future}, true},
		// Cancelling stops the renewal; it does not end the period already paid for.
		"cancelled but still inside the period": {
			&Subscription{IsActive: true, Status: subStateCanceled, CurrentPeriodEnd: future}, true},
		"cancelled and past the period": {
			&Subscription{IsActive: true, Status: subStateCanceled, CurrentPeriodEnd: past}, false},
		// Play is retrying a failed card. Cutting access here loses subscribers who have
		// done nothing wrong.
		"grace period": {
			&Subscription{IsActive: true, Status: subStateGrace, CurrentPeriodEnd: future}, true},
		"on hold": {
			&Subscription{IsActive: true, Status: "ON_HOLD", CurrentPeriodEnd: future}, false},
		"paused": {
			&Subscription{IsActive: true, Status: "PAUSED", CurrentPeriodEnd: future}, false},
		"pending": {
			&Subscription{IsActive: true, Status: "PENDING", CurrentPeriodEnd: future}, false},
		"expired": {
			&Subscription{IsActive: true, Status: "EXPIRED", CurrentPeriodEnd: past}, false},
		"active but lapsed": {
			&Subscription{IsActive: true, Status: subStateActive, CurrentPeriodEnd: past}, false},
		"soft-deleted row": {
			&Subscription{IsActive: false, Status: subStateActive, CurrentPeriodEnd: future}, false},
		"unparseable expiry": {
			&Subscription{IsActive: true, Status: subStateActive, CurrentPeriodEnd: "soon"}, false},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			if got := testCase.subscription.hasAccess(time.Now()); got != testCase.want {
				t.Errorf("hasAccess() = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestSubscriptionViewWithoutARow(t *testing.T) {
	view := subscriptionView(nil, false, time.Now())

	if view["status"] != subStateNone {
		t.Errorf("status = %v, want %v", view["status"], subStateNone)
	}
	if view["hasAccess"] != false {
		t.Errorf("hasAccess = %v, want false", view["hasAccess"])
	}
	if view["complimentary"] != false {
		t.Errorf("complimentary = %v, want false", view["complimentary"])
	}
}

// A grant unlocks the app but does not pretend to be a purchase: the status still says
// what Play says, so the settings card never shows a plan nobody bought.
func TestSubscriptionViewWithAGrant(t *testing.T) {
	past := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)

	cases := map[string]*Subscription{
		"never subscribed": nil,
		"lapsed subscription": {
			IsActive: true, Status: "EXPIRED", CurrentPeriodEnd: past},
	}

	for name, subscription := range cases {
		t.Run(name, func(t *testing.T) {
			view := subscriptionView(subscription, true, time.Now())

			if view["hasAccess"] != true {
				t.Errorf("hasAccess = %v, want true", view["hasAccess"])
			}
			if view["complimentary"] != true {
				t.Errorf("complimentary = %v, want true", view["complimentary"])
			}
			want := subStateNone
			if subscription != nil {
				want = subscription.Status
			}
			if view["status"] != want {
				t.Errorf("status = %v, want %v", view["status"], want)
			}
		})
	}
}

func TestGetComplimentary(t *testing.T) {
	cases := map[string]struct {
		item *Complimentary
		want bool
	}{
		"no grant":      {nil, false},
		"active grant":  {&Complimentary{IsActive: true}, true},
		"revoked grant": {&Complimentary{IsActive: false}, false},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			useFakeDB(t, &fakeDynamo{
				getItemFunc: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					if sk := input.Key["SK"].(*types.AttributeValueMemberS).Value; sk != complimentarySK {
						t.Errorf("read SK %q, want %q", sk, complimentarySK)
					}
					if testCase.item == nil {
						return &dynamodb.GetItemOutput{}, nil
					}
					return &dynamodb.GetItemOutput{Item: mustMarshal(t, *testCase.item)}, nil
				},
			})

			grant, err := getComplimentary(context.Background(), "uid-1")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := grant != nil; got != testCase.want {
				t.Errorf("granted = %v, want %v", got, testCase.want)
			}
		})
	}
}

// GET /me and GET /subscription are what the client picks the paywall from, so a grant
// has to reach them as well as the gate.
func TestSessionEndpointsReportAGrant(t *testing.T) {
	handlers := map[string]handlerFunc{
		"GET /me":           handleGetMe,
		"GET /subscription": handleGetSubscription,
	}

	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			useFakeDB(t, &fakeDynamo{
				getItemFunc: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					if input.Key["SK"].(*types.AttributeValueMemberS).Value == complimentarySK {
						return &dynamodb.GetItemOutput{Item: mustMarshal(t, Complimentary{IsActive: true})}, nil
					}
					return &dynamodb.GetItemOutput{}, nil
				},
			})

			_, body, err := handler(context.Background(), requestContext{UID: "uid-1"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			view := body.(map[string]interface{})["subscription"].(map[string]interface{})
			if view["hasAccess"] != true || view["complimentary"] != true {
				t.Errorf("hasAccess = %v, complimentary = %v; want both true",
					view["hasAccess"], view["complimentary"])
			}
		})
	}
}

// Paying users are the common case and must not pay for the grant lookup on every request.
func TestComplimentaryIsNotReadForAPayingUser(t *testing.T) {
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	useFakeDB(t, &fakeDynamo{
		getItemFunc: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			t.Errorf("read %v; the subscription already grants access", input.Key["SK"])
			return &dynamodb.GetItemOutput{}, nil
		},
	})

	complimentary, err := complimentaryAccess(context.Background(), "uid-1",
		&Subscription{IsActive: true, Status: subStateActive, CurrentPeriodEnd: future}, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if complimentary {
		t.Error("access that came from the subscription was reported as complimentary")
	}
}

// ---------------------------------------------------------------------------
// Mapping Play's response
// ---------------------------------------------------------------------------

func TestFromSubscriptionPurchaseV2(t *testing.T) {
	purchase := &androidpublisher.SubscriptionPurchaseV2{
		SubscriptionState:    "SUBSCRIPTION_STATE_ACTIVE",
		AcknowledgementState: playAcknowledged,
		ExternalAccountIdentifiers: &androidpublisher.ExternalAccountIdentifiers{
			ObfuscatedExternalAccountId: "uid-1",
		},
		LineItems: []*androidpublisher.SubscriptionPurchaseLineItem{{
			ProductId:        "appstarter_pro",
			ExpiryTime:       "2026-10-04T09:12:44Z",
			AutoRenewingPlan: &androidpublisher.AutoRenewingPlan{AutoRenewEnabled: true},
			OfferDetails: &androidpublisher.OfferDetails{
				BasePlanId: "annual",
				OfferId:    "freetrial14",
			},
		}},
	}

	got, err := fromSubscriptionPurchaseV2(purchase)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Play's prefix is trimmed so a stored row reads against Play's own documentation.
	if got.Status != subStateActive {
		t.Errorf("Status = %q, want %q", got.Status, subStateActive)
	}
	if got.ProductID != "appstarter_pro" {
		t.Errorf("ProductID = %q", got.ProductID)
	}
	if !got.IsTrial {
		t.Error("an applied offer is the free trial; IsTrial should be true")
	}
	// Which plan they bought, so the app can name it without guessing from the dates.
	if got.BasePlanID != "annual" {
		t.Errorf("BasePlanID = %q, want annual", got.BasePlanID)
	}
	if !got.AutoRenewing {
		t.Error("AutoRenewing = false, want true")
	}
	if !got.Acknowledged {
		t.Error("Acknowledged = false, want true")
	}
	if got.ExternalAccount != "uid-1" {
		t.Errorf("ExternalAccount = %q, want uid-1", got.ExternalAccount)
	}
	if got.ExpiryTime.UTC().Format(time.RFC3339) != "2026-10-04T09:12:44Z" {
		t.Errorf("ExpiryTime = %v", got.ExpiryTime)
	}
}

// No offer applied means the user is paying the base plan — they used their trial up, or
// bought after it lapsed.
func TestFromSubscriptionPurchaseV2WithoutAnOfferIsNotATrial(t *testing.T) {
	purchase := &androidpublisher.SubscriptionPurchaseV2{
		SubscriptionState: "SUBSCRIPTION_STATE_ACTIVE",
		LineItems: []*androidpublisher.SubscriptionPurchaseLineItem{{
			ProductId:  "appstarter_pro",
			ExpiryTime: "2026-10-04T09:12:44Z",
		}},
	}

	got, err := fromSubscriptionPurchaseV2(purchase)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.IsTrial {
		t.Error("IsTrial = true with no offer applied")
	}
	if got.AutoRenewing {
		t.Error("AutoRenewing = true with no autoRenewingPlan")
	}
}

func TestFromSubscriptionPurchaseV2Rejects(t *testing.T) {
	cases := map[string]*androidpublisher.SubscriptionPurchaseV2{
		"nil":            nil,
		"no line items":  {SubscriptionState: "SUBSCRIPTION_STATE_ACTIVE"},
		"bad expiryTime": {LineItems: []*androidpublisher.SubscriptionPurchaseLineItem{{ExpiryTime: "whenever"}}},
	}

	for name, purchase := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := fromSubscriptionPurchaseV2(purchase); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestPlayNotFound(t *testing.T) {
	if !playNotFound(&googleapi.Error{Code: http.StatusNotFound}) {
		t.Error("a 404 from Play should report as not found")
	}
	if playNotFound(&googleapi.Error{Code: http.StatusInternalServerError}) {
		t.Error("a 500 from Play is not a missing purchase")
	}
	if playNotFound(errors.New("dial tcp: timeout")) {
		t.Error("a transport failure is not a missing purchase")
	}
}

// ---------------------------------------------------------------------------
// POST /subscription/verify
// ---------------------------------------------------------------------------

func TestVerifyPurchaseStoresTheEntitlement(t *testing.T) {
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	play := &fakePlay{purchase: livePurchase()}
	usePlayClient(t, play)

	status, body, err := handleVerifyPurchase(context.Background(), requestContext{
		UID:  "uid-1",
		Body: `{"purchaseToken":"token-abc"}`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want %d", status, http.StatusOK)
	}

	view := body.(map[string]interface{})["subscription"].(map[string]interface{})
	if view["hasAccess"] != true {
		t.Error("a live purchase should grant access")
	}

	if len(fake.transactCalls) != 1 {
		t.Fatalf("wrote %d times, want 1", len(fake.transactCalls))
	}
	item := fake.transactCalls[0].TransactItems[0].Put.Item
	if got := item["SK"]; got == nil {
		t.Fatal("no SK on the written item")
	}
	var stored Subscription
	if err := attributevalue.UnmarshalMap(item, &stored); err != nil {
		t.Fatalf("unmarshal stored item: %v", err)
	}
	if stored.PurchaseToken != "token-abc" {
		t.Errorf("stored purchaseToken = %q, want token-abc", stored.PurchaseToken)
	}
	if stored.Status != subStateActive || !stored.IsActive {
		t.Errorf("stored status = %q isActive = %v", stored.Status, stored.IsActive)
	}
}

// Google refunds a subscription that is not acknowledged within three days, so this is
// not optional bookkeeping.
func TestVerifyPurchaseAcknowledgesAnUnacknowledgedPurchase(t *testing.T) {
	useFakeDB(t, &fakeDynamo{})
	play := &fakePlay{purchase: livePurchase()}
	usePlayClient(t, play)

	if _, _, err := handleVerifyPurchase(context.Background(), requestContext{
		UID:  "uid-1",
		Body: `{"purchaseToken":"token-abc"}`,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(play.ackCalls) != 1 {
		t.Fatalf("acknowledged %d times, want 1", len(play.ackCalls))
	}
	if play.ackCalls[0] != "appstarter_pro token-abc" {
		t.Errorf("acknowledged %q", play.ackCalls[0])
	}
}

func TestVerifyPurchaseDoesNotReacknowledge(t *testing.T) {
	useFakeDB(t, &fakeDynamo{})
	purchase := livePurchase()
	purchase.Acknowledged = true
	play := &fakePlay{purchase: purchase}
	usePlayClient(t, play)

	if _, _, err := handleVerifyPurchase(context.Background(), requestContext{
		UID:  "uid-1",
		Body: `{"purchaseToken":"token-abc"}`,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(play.ackCalls) != 0 {
		t.Errorf("acknowledged an already-acknowledged purchase: %v", play.ackCalls)
	}
}

// A failed acknowledgement must not cost a paying user their access. The client
// re-verifies on launch, which retries it well inside Google's three-day window.
func TestVerifyPurchaseStillGrantsAccessWhenAcknowledgementFails(t *testing.T) {
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	usePlayClient(t, &fakePlay{purchase: livePurchase(), ackErr: errors.New("play unreachable")})

	_, body, err := handleVerifyPurchase(context.Background(), requestContext{
		UID:  "uid-1",
		Body: `{"purchaseToken":"token-abc"}`,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	view := body.(map[string]interface{})["subscription"].(map[string]interface{})
	if view["hasAccess"] != true {
		t.Error("access should survive a failed acknowledgement")
	}
	if len(fake.transactCalls) != 1 {
		t.Errorf("wrote %d times, want 1", len(fake.transactCalls))
	}
}

// The check that stops one account's purchase unlocking another's.
func TestVerifyPurchaseRejectsAnotherAccountsPurchase(t *testing.T) {
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	purchase := livePurchase()
	purchase.ExternalAccount = "someone-else"
	usePlayClient(t, &fakePlay{purchase: purchase})

	_, _, err := handleVerifyPurchase(context.Background(), requestContext{
		UID:  "uid-1",
		Body: `{"purchaseToken":"token-abc"}`,
	})
	if err == nil {
		t.Fatal("expected the purchase to be rejected")
	}
	if got := middleware.AsAPIError(err).Status; got != http.StatusForbidden {
		t.Errorf("status = %d, want %d", got, http.StatusForbidden)
	}
	if len(fake.transactCalls) != 0 {
		t.Error("a rejected purchase must not be stored")
	}
}

func TestVerifyPurchaseRejects(t *testing.T) {
	cases := map[string]struct {
		body       string
		getErr     error
		wantStatus int
	}{
		"unreadable body": {body: `{`, wantStatus: http.StatusBadRequest},
		"missing token":   {body: `{}`, wantStatus: http.StatusBadRequest},
		"blank token":     {body: `{"purchaseToken":"   "}`, wantStatus: http.StatusBadRequest},
		"token Play does not know": {
			body:       `{"purchaseToken":"nonsense"}`,
			getErr:     &googleapi.Error{Code: http.StatusNotFound},
			wantStatus: http.StatusBadRequest,
		},
		"Play is down": {
			body:       `{"purchaseToken":"token-abc"}`,
			getErr:     errors.New("503"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			useFakeDB(t, &fakeDynamo{})
			usePlayClient(t, &fakePlay{purchase: livePurchase(), getErr: testCase.getErr})

			_, _, err := handleVerifyPurchase(context.Background(), requestContext{
				UID:  "uid-1",
				Body: testCase.body,
			})
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := middleware.AsAPIError(err).Status; got != testCase.wantStatus {
				t.Errorf("status = %d, want %d", got, testCase.wantStatus)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The gate
// ---------------------------------------------------------------------------

func TestRequireAccess(t *testing.T) {
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)

	live := &Subscription{IsActive: true, Status: subStateActive, CurrentPeriodEnd: future}
	lapsed := &Subscription{IsActive: true, Status: "EXPIRED", CurrentPeriodEnd: past}
	granted := &Complimentary{IsActive: true}
	revoked := &Complimentary{IsActive: false}

	cases := map[string]struct {
		level         access
		subscription  *Subscription
		complimentary *Complimentary
		profile       *Profile
		wantStatus    int
	}{
		"public needs nothing":    {accessPublic, nil, nil, nil, 0},
		"signed in needs nothing": {accessSignedIn, nil, nil, nil, 0},
		"paid without a subscription": {
			accessPaid, nil, nil, nil, http.StatusPaymentRequired},
		"paid with a subscription": {accessPaid, live, nil, nil, 0},

		// A grant stands in for the subscription, including after a Play purchase has
		// lapsed — the case a hand-made SUBSCRIPTION row could not survive.
		"paid with a grant":                       {accessPaid, nil, granted, nil, 0},
		"paid with a grant and a lapsed purchase": {accessPaid, lapsed, granted, nil, 0},
		"paid with a revoked grant": {
			accessPaid, nil, revoked, nil, http.StatusPaymentRequired},

		// The wizard runs before the user is asked to pay.
		"onboarding with no profile yet": {
			accessOnboarding, nil, nil, nil, 0},
		"onboarding part-way through the wizard": {
			accessOnboarding, nil, nil, &Profile{IsActive: true, InitializationStep: stepProfile}, 0},
		// ...but once it is finished these are ordinary paid writes. Leaving them open
		// would give a lapsed user a free way back into the app.
		"onboarding after the wizard, unpaid": {
			accessOnboarding, nil, nil, &Profile{IsActive: true, InitializationStep: stepCompleted},
			http.StatusPaymentRequired},
		"onboarding after the wizard, paid": {
			accessOnboarding, live, nil, &Profile{IsActive: true, InitializationStep: stepCompleted}, 0},
		"onboarding after the wizard, granted": {
			accessOnboarding, nil, granted, &Profile{IsActive: true, InitializationStep: stepCompleted}, 0},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeDynamo{
				getItemFunc: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					sk := input.Key["SK"].(*types.AttributeValueMemberS).Value
					switch sk {
					case subscriptionSK:
						if testCase.subscription == nil {
							return &dynamodb.GetItemOutput{}, nil
						}
						return &dynamodb.GetItemOutput{Item: mustMarshal(t, *testCase.subscription)}, nil
					case complimentarySK:
						if testCase.complimentary == nil {
							return &dynamodb.GetItemOutput{}, nil
						}
						return &dynamodb.GetItemOutput{Item: mustMarshal(t, *testCase.complimentary)}, nil
					case profileSK:
						if testCase.profile == nil {
							return &dynamodb.GetItemOutput{}, nil
						}
						return &dynamodb.GetItemOutput{Item: mustMarshal(t, *testCase.profile)}, nil
					}
					return &dynamodb.GetItemOutput{}, nil
				},
			}
			useFakeDB(t, fake)

			err := requireAccess(context.Background(), testCase.level, "uid-1")
			if testCase.wantStatus == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected the request to be refused")
			}
			if got := middleware.AsAPIError(err).Status; got != testCase.wantStatus {
				t.Errorf("status = %d, want %d", got, testCase.wantStatus)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// POST /webhooks/play
// ---------------------------------------------------------------------------

func rtdnBody(t *testing.T, notification developerNotification) string {
	t.Helper()

	payload, err := json.Marshal(notification)
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}

	envelope := map[string]interface{}{
		"message": map[string]string{
			"data":      base64.StdEncoding.EncodeToString(payload),
			"messageId": "1",
		},
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return string(encoded)
}

func subscriptionNotification(token string) developerNotification {
	notification := developerNotification{PackageName: "com.example.appstarter"}
	notification.SubscriptionNotification = &struct {
		NotificationType int    `json:"notificationType"`
		PurchaseToken    string `json:"purchaseToken"`
		SubscriptionID   string `json:"subscriptionId"`
	}{NotificationType: 2, PurchaseToken: token, SubscriptionID: "appstarter_pro"}
	return notification
}

func TestPlayNotificationAppliesTheRenewal(t *testing.T) {
	t.Setenv(playRTDNSecretEnv, "s3cret")
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	usePlayClient(t, &fakePlay{purchase: livePurchase()})

	status, _, err := handlePlayNotification(context.Background(), requestContext{
		Query: map[string]string{"token": "s3cret"},
		Body:  rtdnBody(t, subscriptionNotification("token-abc")),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want %d", status, http.StatusOK)
	}
	if len(fake.transactCalls) != 1 {
		t.Fatalf("wrote %d times, want 1", len(fake.transactCalls))
	}

	var stored Subscription
	if err := attributevalue.UnmarshalMap(fake.transactCalls[0].TransactItems[0].Put.Item, &stored); err != nil {
		t.Fatalf("unmarshal stored item: %v", err)
	}
	// The notification carries no identity; the obfuscated account id on the purchase is
	// the only thread back to a user.
	if stored.PK != userPK("uid-1") {
		t.Errorf("stored under %q, want %q", stored.PK, userPK("uid-1"))
	}
}

func TestPlayNotificationRejectsABadSecret(t *testing.T) {
	t.Setenv(playRTDNSecretEnv, "s3cret")
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	usePlayClient(t, &fakePlay{purchase: livePurchase()})

	for name, token := range map[string]string{"wrong": "guess", "missing": ""} {
		t.Run(name, func(t *testing.T) {
			_, _, err := handlePlayNotification(context.Background(), requestContext{
				Query: map[string]string{"token": token},
				Body:  rtdnBody(t, subscriptionNotification("token-abc")),
			})
			if err == nil {
				t.Fatal("expected the call to be refused")
			}
			if got := middleware.AsAPIError(err).Status; got != http.StatusUnauthorized {
				t.Errorf("status = %d, want %d", got, http.StatusUnauthorized)
			}
		})
	}
	if len(fake.transactCalls) != 0 {
		t.Error("an unauthenticated notification must not be applied")
	}
}

// Pub/Sub retries any non-2xx for days. A payload that will fail identically every time
// is acknowledged rather than left to loop.
func TestPlayNotificationSwallowsWhatARetryCannotFix(t *testing.T) {
	cases := map[string]struct {
		body     string
		purchase *playPurchase
		getErr   error
	}{
		"unparseable envelope": {body: `not json`},
		"data is not base64":   {body: `{"message":{"data":"!!!!"}}`},
		"test notification": {
			body: func() string {
				notification := developerNotification{}
				notification.TestNotification = &struct {
					Version string `json:"version"`
				}{Version: "1.0"}
				return rtdnBody(t, notification)
			}(),
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv(playRTDNSecretEnv, "s3cret")
			fake := &fakeDynamo{}
			useFakeDB(t, fake)
			usePlayClient(t, &fakePlay{purchase: livePurchase()})

			status, _, err := handlePlayNotification(context.Background(), requestContext{
				Query: map[string]string{"token": "s3cret"},
				Body:  testCase.body,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status != http.StatusOK {
				t.Errorf("status = %d, want %d", status, http.StatusOK)
			}
			if len(fake.transactCalls) != 0 {
				t.Error("nothing should have been written")
			}
		})
	}
}

// A purchase with no obfuscated account id cannot be attributed to anybody, and no
// number of retries will change that.
func TestPlayNotificationDropsAnUnattributablePurchase(t *testing.T) {
	t.Setenv(playRTDNSecretEnv, "s3cret")
	fake := &fakeDynamo{}
	useFakeDB(t, fake)
	purchase := livePurchase()
	purchase.ExternalAccount = ""
	usePlayClient(t, &fakePlay{purchase: purchase})

	status, _, err := handlePlayNotification(context.Background(), requestContext{
		Query: map[string]string{"token": "s3cret"},
		Body:  rtdnBody(t, subscriptionNotification("token-abc")),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want %d", status, http.StatusOK)
	}
	if len(fake.transactCalls) != 0 {
		t.Error("nothing should have been written")
	}
}

// Play being unreachable is worth a retry, unlike everything above.
func TestPlayNotificationAsksForARetryWhenPlayIsDown(t *testing.T) {
	t.Setenv(playRTDNSecretEnv, "s3cret")
	useFakeDB(t, &fakeDynamo{})
	usePlayClient(t, &fakePlay{getErr: errors.New("503")})

	_, _, err := handlePlayNotification(context.Background(), requestContext{
		Query: map[string]string{"token": "s3cret"},
		Body:  rtdnBody(t, subscriptionNotification("token-abc")),
	})
	if err == nil {
		t.Fatal("expected a non-2xx so Pub/Sub retries")
	}
	if got := middleware.AsAPIError(err).Status; got != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", got, http.StatusInternalServerError)
	}
}
