# AppStarter (backend)

The project conventions live in the Copilot instructions, shared by every AI tool used here:

@.github/copilot-instructions.md

## Related repositories

- `../AppStarter-Mobile`: the Flutter client. It keeps a copy of `docs/openapi.yaml` at
  `docs/api/openapi.yaml`; when the contract changes, say so, so the copy and the app are
  updated too.

## Deploys

Pushing to `main` deploys to production (`.github/workflows/deploy-api.yml`). Work on a
branch unless the user says otherwise, and never run `terraform apply` or
`scripts/set-lambda-env.ps1` without being asked.
