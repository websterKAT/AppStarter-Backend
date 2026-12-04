package middleware

import (
	"context"
	"errors"
	"os"
	"strings"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/api/option"
)

var firebaseAuthClient *auth.Client

// InitFirebaseAuth initialises the Firebase Admin SDK using the service account
// JSON stored in the FIREBASE_SERVICE_ACCOUNT_JSON environment variable.
// Call this once per cold start, from setup() in main.go.
func InitFirebaseAuth(ctx context.Context) error {
	serviceAccountJSON := os.Getenv("FIREBASE_SERVICE_ACCOUNT_JSON")
	if serviceAccountJSON == "" {
		return errors.New("FIREBASE_SERVICE_ACCOUNT_JSON environment variable is not set")
	}

	opt := option.WithCredentialsJSON([]byte(serviceAccountJSON))
	app, err := firebase.NewApp(ctx, nil, opt)
	if err != nil {
		return err
	}

	firebaseAuthClient, err = app.Auth(ctx)
	return err
}

// VerifyToken extracts and verifies a Firebase ID token from an Authorization header.
// Returns the verified token (containing UID, email, claims, etc.) or an error.
func VerifyToken(ctx context.Context, authHeader string) (*auth.Token, error) {
	if firebaseAuthClient == nil {
		return nil, errors.New("firebase auth client is not initialised")
	}

	// Support both "Authorization: Bearer <token>" and lowercased header value
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return nil, errors.New("authorization header must be in the format: Bearer <token>")
	}

	idToken := strings.TrimPrefix(authHeader, "Bearer ")
	if idToken == "" {
		return nil, errors.New("bearer token is empty")
	}

	return firebaseAuthClient.VerifyIDToken(ctx, idToken)
}

// DeleteUser removes a user's Firebase identity, which revokes their ability to sign in
// and obtain a new token. An identity that is already gone counts as success: account
// deletion is resumable, and a retry must not fail on the half it finished last time.
func DeleteUser(ctx context.Context, uid string) error {
	if firebaseAuthClient == nil {
		return errors.New("firebase auth client is not initialised")
	}

	if err := firebaseAuthClient.DeleteUser(ctx, uid); err != nil && !auth.IsUserNotFound(err) {
		return err
	}
	return nil
}
