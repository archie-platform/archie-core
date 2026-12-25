# User authorisation boundaries

Archie separates authentication (which person or service is calling) from
permission to act on a resource, and separates both from judgement (whether a
concrete action may run). This inventory follows the
[OWASP Authentication Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html)
and
[Authorization Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html).
It names the enforcement points in the single binary and the test that would
catch each one regressing. It is not a compliance certification.

The legacy six-service enforcement, which this replaces, is in the orphaned
tree under `internal/` and is deleted with it. Whether that code still enforces
anything is not a question worth asking: nothing in `cmd/archie` calls it.

## Transport and authority

The browser speaks HTTP/JSON and SSE to one process. It is the only boundary a
person reaches: there are no internal service listeners, no task credentials
and no RPC trust boundary left to get wrong.

```
browser ──HTTP──► httpapi guard ──► module handler ──► judgement ──► connector
                             └───► governance Cedar chain
```

Three credential kinds remain, and they must stay distinct:

- **A browser session cookie** set by a sign-in, which a person holds.
- **A personal API token**, which a person creates and revokes, stored as a hash.
- **The bootstrap admin token**, held only as a hash, which admits a caller as
  the shared token owner flagged as instance admin.

The admin token is deliberately not a person: it cannot approve an action or a
proposal, and it cannot answer anything that needs a signed-in human.

## The two gates every request passes

**`internal/platform/httpapi` admits the request**, in a fixed order, before any
handler runs:

1. Cross-origin protection, because the browser sends the session cookie with
   any request to this origin.
2. An operation that declares no access is refused. Registration through
   `httpapi.Register` is the only way to add an operation, and it requires an
   `Access` value, so a forgotten declaration fails closed.
3. Authentication: 401 for a refused credential, 503 when the authenticator
   itself is unavailable.
4. Instance administrator, where the operation asks for it.
5. Authorization: the declared action on the declared resource kind, decided by
   the policy chain. A missing authorizer is a 503, never an allow.

`TestOperationAccess` and `TestOperationsDeclareAccess` cover the first two, and
`TestRequestsAreAudited` covers the audit hook.

**`modules/governance` decides the policy question**: the Cedar chain over
instance → organisation → workspace → object.

- A forbid at any level wins, and every applicable level must permit.
- A level whose stored policy cannot be parsed denies that whole level.
- Before the stored policies load, the chain refuses rather than allowing.
- An organisation with no org-level policy denies, so an empty configuration
  does not silently allow everything.

Evidence: `TestAuthorizeWithoutOrgPolicies`, `TestPendingChainRefusesUntilLoaded`,
`TestInvalidInstancePolicy`, `TestLiveAppliesAPolicyEditBeforeTheNextDecision`,
`TestShippedPolicyDeletion`, `TestCustomRoleAndMemberStatePolicy`,
`TestWorkspaceEnvironment`.

Every decision, allowed or refused, is recorded with the principal, action,
resource kind and resource ID, and `list-access-decisions` reads that record.
Each deciding policy carries the level that evaluated it, and the decision's
own `level` is the deciding level, so an instance action names an instance
policy rather than an org role. `list-access-vocabulary` maps every policy ID
a decision names to a label and description, alongside the role vocabulary.

## What the shipped policies grant

Seeded per organisation with reserved IDs, so a reset restores them:

| Policy | Grants |
| --- | --- |
| `org-role-read` | Every role reads the org's resources and logs, not a secret's value |
| `org-role-edit` | Developer and above create, update and run workspace resources and org workflows |
| `org-role-admin` | Adds approve, secret values and member administration |
| `org-role-owner` | The owner's full grant |
| `org-workload` | The principal background work acts as |
| `org-self-service` | Every member manages their own account, conversations and notes |

Reading a secret's value is `read_secret`, a separate action, so a viewer can see
that a credential exists without seeing it. `TestReadAuditRoleBoundary`,
`TestSeedShippedPolicies`.

The instance level has its own shipped policy, `instance-admin`. It grants the
owner of the default operating organisation, the instance administrator,
actions on instance-level resources. An instance resource is decided by the
instance level alone, so an org role never grants or explains instance access.
`TestInstanceResourcesAreDecidedAtInstanceLevel`.

## Identity and sign-in

- Identities have a kind and a lifecycle; only an active identity can act. There
  is exactly one system identity, and validation refuses a system identity with
  any other ID, or that ID on another kind. `TestAuthenticateRequest`.
- Bootstrap setup commits the owner atomically and closes behind a lock; later
  account creation needs `manage_members`. `TestBootstrapRequiresThePublicOrigin`.
- Passwords are hashed with a per-password salt after length and common-password
  checks, sign-in refusals are generic, sessions are stored hashed and expire,
  and logout, a password change or a suspension revokes them.
- Passkeys use a configured relying-party origin, a browser-bound single-use
  expiring challenge, and a verified signature with user verification.
- OIDC verifies discovery, a signed ID token with issuer, audience and expiry,
  PKCE, state and nonce, and resolves a verified subject to an active identity.
  A login never grants membership, never links accounts by unverified email, and
  never creates an administrator.
- Security administration is a capability, not a role: it needs a fresh passkey
  assertion, lasts fifteen minutes, is bound to the session and to its own
  ceremony subject, and cannot be revoked from the last person who holds it.
  `modules/governance/security_admin_test.go`.

## Personal data stays personal

Cedar permission is not ownership of another person's private data. Conversations,
notes, passkeys, recovery codes and personal tokens are bound to the person by
the module that stores them, and no organisation or instance admin role
overrides that.

| Boundary | Enforcement | Evidence |
| --- | --- | --- |
| Conversations and turns | A session belongs to one person; a turn acts as its owner's current memberships, read fresh, so withdrawn access is not carried | `TestConversationsBelongToTheirOwner`, `TestTurnActsWithItsOwnersAccess` |
| Chat tools | Discovery and invocation make the same per-tool decision, so a tool the person may not use is never described to the model; a tool withdrawn mid-turn ends the turn | `TestToolDiscoveryFollowsThePerson`, `TestToolDiscoveryFailsClosed`, `TestOmittedToolCannotRun`, `TestGuardStopsATurnWhenAccessIsWithdrawn` |
| Notes | Scoped to the acting person; a scope comes from the turn's owner, never from the model | `TestOwnNotesOnlyByID`, `TestNotesReadsForTheActingPerson`, `TestRememberWritesTheActingPersonScope` |
| Personal API tokens | Owner comes from the authenticated principal; only the hash is stored; a caller revokes only its own | `TestPersonalTokenOwner` group in `modules/governance` |

## Actions that change the world

Authorisation says whether a person may ask. Judgement says whether the concrete
action may run, and it runs only what it judged.

- Hard rules refuse first; every guard sets a ceiling; the action runs at the
  lowest. `TestUnreadableHardRulesRefuse`, `TestGuardExtensionsDecideAtTheLowestCeiling`.
- Execution re-hashes the action and refuses one that differs from the judged
  action, so a held approval cannot be replayed against different input.
  `TestBindingDigestCoversTheWholeAction`, `TestInvokeRunsOnlyTheJudgedAction`.
- Chat refuses tools that change privileges, access secrets or declare no
  effects, for the organisation owner too. `TestChatProhibitsPrivilegedActions`.
- A conversation that has read untrusted content cannot write memory, and its
  runnable actions drop to propose-and-wait. `modules/chat/taint_test.go`.
- The model never runs git: a sandbox clones with a read credential, and commits
  and pushes have no step type in the vocabulary at all.

## Approvals

- An approval binds the decision ID and the action digest it was raised for. An
  answer that names another decision, or an action whose input changed since it
  was shown, runs nothing. `TestCoversStillBindsARequestRecordedBeforeItListedItsActions`.
- A settled request cannot be answered again and a late answer is refused, not
  read as consent. `TestSettleableRefusesASecondAnswerOrALateOne`.
- Four-eyes segregation of duties refuses an initiator approving their own
  action. `TestSoDRefusesSelfApproval`.
- An irreversible action needs a passkey assertion made for that request.
  `TestIrreversibleActionsNeedFreshAuthentication`.
- The answerer is resolved to an account whose role may approve; two accounts
  with the same display name stay distinct. `TestChannelAnswerComesFromALinkedAccountWhoseRoleMayApprove`,
  `TestAnswerersWithTheSameNameRecordDifferentIDs`.
- Refusals are recorded and audited rather than dropped. `TestUseAuditRecordsRefusals`.

## Inbound events

- A webhook's HMAC is verified over the raw body before the connector parses it,
  in constant time, and a token source is checked before the body is read.
- An unknown source and a failed verification give the same response, so the
  endpoint cannot be used to discover which paths exist.
- The source's delivery policy is evaluated against the real client address,
  behind trusted proxies only. `TestIntakeAppliesTheDeliveryPolicyBeforeStoring`,
  `TestIntakeEvaluatesThePolicyAgainstTheClientBehindTrustedProxies`,
  `TestIntakeRecordsHowEachDeliveryWasVerified`.
- Captures keep neither the signature header nor any header that names a
  credential.
- Mappings and event types are visible only through the source they belong to.
  `TestMappingsAreVisibleOnlyThroughVisibleEventTypes`,
  `TestMappingCannotUseAnotherPersonsEventType`.

## Runs and background work

- A run is authorized at start and again at every claim, so a run whose access
  was withdrawn does not start. `TestRunsAreAuthorizedAtStartAndAtEveryClaim`.
- Background work acts as the workload principal, not as the operator who
  triggered it, and a trigger's own access is checked before it starts a run.
  `TestTriggersStartRunsAsTheWorkload`.
- A sandbox reaches Archie only through a per-run tool endpoint with its own
  expiring token, and a call outside the judged policy is recorded as a finding.
- A disabled workflow is never started. `TestDisabledWorkflowIsNeverStarted`.

## Audit

The runtime role holds `SELECT, INSERT` on the `audit` schema, so an audit row
cannot be updated or deleted with the credentials the process runs under.
`read_audit` gates the read side, with the org scope coming from the principal
rather than the query, and an export needs an explicit range and is
rate-limited per identity.

## Secrets

Credentials are sealed with age and bound to a label naming where they are
stored, so a value copied into another row does not open there. A model
provider's credential is resolved in organisation scope with no person attached,
so it can never reach a person-scoped or another organisation's credential.
Notes are minimised on write: a credential-shaped value is redacted rather than
stored. `TestRememberRedactsASecretShapedValue`, `TestMinimised`.

## Verification limits

This inventory is a map, not a proof. What it does not claim:

- Any compliance certification, or that a control above satisfies a named
  framework.
- That a denied-request test proves the feature works. It proves a refusal.
- That the shipped policies suit an organisation without review; the seeded
  roles are a starting point, and an operator editing them owns the result.
- Anything about the orphaned tree under `internal/`. It is being deleted and is
  deliberately out of scope.
