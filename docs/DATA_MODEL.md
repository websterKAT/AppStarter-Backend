# Data model

One DynamoDB table (`appstarter_data` until renamed), keys `PK` and `SK`, both strings,
on-demand billing. Every item a user owns lives in their partition:

```
PK = USER#<firebase uid>
```

The sort key says what the item is. Singletons have a fixed SK; collections are a prefix
plus an id, so one `begins_with(SK, prefix)` query reads the whole collection.

Because everything a user owns shares one partition, account deletion is one query plus
batched deletes (`deleteUserData` in `lambdas/api/db.go`), and nothing can survive it in
another corner of the table. Keep new entities under `USER#<uid>` for the same reason.

## Conventions

- Attribute names are camelCase; `PK` and `SK` stay uppercase.
- Every item carries `entityType`, `createdAt`, `updatedAt` (RFC 3339, UTC), `isActive`
  and `version` (1 on create, +1 on every write).
- Deletes are soft (`isActive: false`) and every read filters them out. Account deletion
  is the one hard delete.
- Writes are conditional, so a missing item is a 404 rather than a silently recreated one,
  and a stale `version` is a 409.
- An item that should expire on its own carries `ttl` (epoch seconds); TTL is enabled on
  the table.
- No GSIs. Add one only when a query on `PK` + `SK` genuinely cannot serve an access
  pattern.

## Items

### PROFILE

Created by onboarding step 1 (`POST /profile`).

| Attribute | Type | Notes |
|---|---|---|
| `PK` / `SK` | S | `USER#<uid>` / `PROFILE` |
| `entityType` | S | `profile` |
| `email` | S | From the token at creation. Not verified for email/password sign-ups, so never trust it for access decisions. |
| `displayName` | S | 1..60 characters |
| `goal` | S | 0..200 characters, saved by `PUT /preferences` |
| `initializationStep` | N | Last onboarding step completed: 1 = profile, 2 = preferences (= completed) |
| audit fields | | `createdAt`, `updatedAt`, `isActive`, `version` |

### SUBSCRIPTION

A cache of what Google Play last reported. Written by `POST /subscription/verify` and the
Play webhook, both through `applyPurchase`, as an unconditional put: Play is always more
current than this row.

| Attribute | Type | Notes |
|---|---|---|
| `PK` / `SK` | S | `USER#<uid>` / `SUBSCRIPTION` |
| `entityType` | S | `subscription` |
| `store` | S | `play` |
| `productId`, `basePlanId` | S | e.g. `appstarter_pro`, `monthly` |
| `purchaseToken` | S | Needed for every later Play call. **Never returned to the client.** |
| `status` | S | Play's state without `SUBSCRIPTION_STATE_`: `ACTIVE`, `CANCELED`, `IN_GRACE_PERIOD`, `ON_HOLD`, `PAUSED`, `PENDING`, `EXPIRED` |
| `isTrial`, `autoRenewing`, `acknowledged` | BOOL | |
| `currentPeriodEnd` | S | RFC 3339. Access needs an entitled status **and** a future `currentPeriodEnd`. |
| audit fields | | |

### COMPLIMENTARY

Free access with no purchase, for testers and support cases. Nothing in the API writes it;
it is put by hand (see the README). Deleting it, or setting `isActive` false, revokes it.

| Attribute | Type | Notes |
|---|---|---|
| `PK` / `SK` | S | `USER#<uid>` / `COMPLIMENTARY` |
| `entityType` | S | `complimentary` |
| `email`, `note` | S | For whoever reads the table later |
| audit fields | | |

### ITEM#

The sample collection (`lambdas/api/item.go`).

| Attribute | Type | Notes |
|---|---|---|
| `PK` / `SK` | S | `USER#<uid>` / `ITEM#<itemId>` |
| `entityType` | S | `item` |
| `itemId` | S | UUIDv7, so SK order is creation order |
| `title` | S | 1..120 characters |
| `notes` | S | 0..2000 characters |
| `done` | BOOL | |
| audit fields | | |

## Access patterns

| Pattern | Operation | Key condition |
|---|---|---|
| Session bootstrap (`GET /me`) | GetItem ×2-3 | `PROFILE`, `SUBSCRIPTION`, then `COMPLIMENTARY` only if the subscription grants nothing |
| Entitlement gate (every paid route) | GetItem | `SUBSCRIPTION` (+ `COMPLIMENTARY`) |
| Onboarding gate | GetItem | `PROFILE` |
| List items, newest first | Query, `ScanIndexForward=false`, filter `isActive` | `PK = USER#<uid> AND begins_with(SK, "ITEM#")` |
| Get / edit / delete one item | GetItem, then conditional Put | `ITEM#<itemId>` |
| Delete account | Query (keys only) + BatchWriteItem | `PK = USER#<uid>` |
| Find a uid by email (support only) | Scan with filter, by hand | see README, "Giving someone the app free" |

When you add an entity, add its section and its access patterns here in the same change.
