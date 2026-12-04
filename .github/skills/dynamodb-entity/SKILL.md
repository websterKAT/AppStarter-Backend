---
name: dynamodb-entity
description: 'Use when designing or adding a new entity/item type to the single-table DynamoDB design, or a new query access pattern. Covers PK/SK conventions, audit fields and updating the data model doc.'
---

# Add a DynamoDB entity (single-table design)

## Procedure

1. **Read [docs/DATA_MODEL.md](../../../docs/DATA_MODEL.md)** first. Reuse an existing SK
   prefix if the new data fits one.
2. **Design the key:**
   - `PK` is `USER#<uid>` (`userPK(uid)`). Keeping every user-owned item in the user's
     partition is what tenant isolation and account deletion rely on. Breaking this for
     global data is a design decision: call it out and ask.
   - A singleton gets a fixed SK (`PROFILE`); a collection gets a prefix plus an id
     (`ITEM#<id>`) so one `begins_with` query reads it. Use UUIDv7 ids (`uuid.NewV7`) when
     creation order matters: SK order is then creation order.
   - Add the SK constant and a key helper in [db.go](../../../lambdas/api/db.go).
   - Don't add a GSI unless `PK` + `SK` cannot serve the access pattern.
3. **Include the standard attributes**: `entityType`, `createdAt`, `updatedAt`, `isActive`,
   `version`, all camelCase. Deletes are soft (`isActive: false`) and reads filter them.
4. **Write conditionally**: `attribute_not_exists(PK)` on create, `attribute_exists(PK)`
   plus `isActive` and `version` on update.
5. **Expiring data** sets `ttl` (epoch seconds); TTL is already on for the table.
6. **Update [docs/DATA_MODEL.md](../../../docs/DATA_MODEL.md)** in the same change: the
   item's attribute table and its rows in the access-pattern table.
7. **Account deletion** already removes everything under `USER#<uid>`. Anything stored
   elsewhere (S3, another table) must be added to `handleDeleteAccount`.
