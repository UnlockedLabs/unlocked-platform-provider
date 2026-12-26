# Common connector contract

`Connector` in `connector.go` is the provider contract. It composes
configuration, student, course, enrollment, launch, progress and restriction
interfaces. Seat, grade and certificate operations aren't in it yet; they're
added with the first connector that implements them. Every operation takes a context and a
typed request and returns a typed result plus an error. `connector_models.go`
defines the requests and results; their JSON form is the `request` and `data` of
the matching v1 route.

A connector may also implement these optional interfaces, which the
workflow checks for:

- `OrgDirectory` (`orgunits.go`): the platform has schools or similar units
  that each UnlockEd facility is mapped to (Essential Education).
- `SAMLIdentifier` and `SignInProvisioning` (`saml.go`): students sign in with
  SAML, with UnlockEd as the identity provider, and the platform creates their
  account on their first sign-in (Essential Education).
- `SAMLRegistrar` and `SAMLLoginBinder` (`saml.go`): the connector adds
  UnlockEd's identity provider to the platform itself and reads back the
  platform's SAML settings, and points students' logins at it (Canvas). A
  launch then sends a signed sign-in to the platform instead of calling
  `LaunchStudent`, naming the student by the login `BindSAMLLogin` returns
  (`SAMLStudent.LoginName`), not their current UnlockEd username, which can
  change after the login was made. Registration updates only a provider that
  already names UnlockEd's identity provider, so a saved ID pointing at
  another one, such as the institution's staff sign-in, is never
  overwritten.
- `SuspendRemoves` (`connector.go`): the platform has no suspended enrollment
  (Kolibri: suspending removes the class membership), so a resume recreates
  the enrollment instead of looking for it.
- `AccountAdopter` (`connector.go`): Provider Platforms created and linked
  the platform's accounts its own way (Kolibri). Before first using such a
  link, the workflow calls `AdoptStudent` with the stored ID and the
  resident's details. It takes the account over only when it's a learner
  carrying those details, and returns its ID as the connector uses it, which
  the workflow saves in place of the old one. Otherwise it returns
  `ErrAccountNotResidents` or `ErrAccountNotLearner` and changes nothing.

`registry.go` holds provider `Registration`s and the immutable `Registry`.
`Supports` checks an adapter's runtime `SupportedOperations`.

The contract carries no vendor concepts. Anything vendor-specific (a role, a
sign-in configuration, a browser address, a tenant) goes in the request's
`Options` map and is interpreted only by that provider's package.

Registered providers: Canvas (`canvas/`), Essential Education
(`essentialed/`) and Kolibri (`kolibri/`); their operations and options are
listed in the README.

## Adding a provider

1. Create `internal/providers/<provider>/` owning its configuration,
   authentication, endpoint mappings, validation, state semantics and pagination.
2. Build an adapter that embeds `providers.Unimplemented{ProviderID: "<id>"}` and
   overrides only operations verified against the vendor's real API.
3. Report only implemented methods from `SupportedOperations()`. Interface
   conformance alone is not capability proof.
4. Register it in `internal/providers/registry/registry.go` with a `Descriptor` whose
   `Operations` match what is implemented. A registration without a factory
   stays discoverable but cannot be invoked.
5. Add the provider's exact API base URL to the allowed-origins setting.

## Rules

- Return `ErrNotImplemented` for anything not implemented. Never simulate
  upstream success or reuse another vendor's authentication as a fallback.
- `ProviderOptions` carries vendor configuration identifiers, never credentials.
  Credentials arrive in the connection and go to the provider's own client
  constructor. The workflow keeps each platform's credentials encrypted on its
  platform record.
- Document every `Options` key the provider reads, and every restriction name
  and level it can enforce. Report unenforceable restrictions as `Unsupported`.
- Progress counts are not universal percentages; keep unknown distinct from zero.
- A launch URL does not prove an authenticated browser session.
- Before enabling a provider, obtain its API and authentication documentation and
  verify against an authorized vendor environment. Unit tests with fakes only
  establish interface and failure behavior.

## Whon the platform workflow relies on

The `/api/platform-provider` workflow (`internal/handlers`) calls connectors this way, so
an adapter used there must behave accordingly:

- **Enrollment states.** `Enrollment.State` is `active`, `invited` or
  `inactive`. Anything else is treated as neither active nor suspended.
  `CreateEnrollment` must return the enrollment as `active`, and
  `ChangeEnrollmentState` must return the state the platform now reports, which the
  workflow compares with the state it asked for.
- **Student identity.** `CreateStudent` receives the resident's UnlockEd login
  identity as `ExternalID`. Creating the same `ExternalID` twice should return
  the existing account. `Enrollment.StudentID` and every `StudentID` the
  workflow sends are the `ProvisionedUser.ID` it recorded.
- **Restrictions.** `ApplyRestrictions` gets `ScopeID` set to the seat
  allocation's ID and these names: `discussions` (`off`, `read_only`,
  `participate`) and `messaging`, `roster`, `collaborations`, `conferences`
  (`on`, `off`). Once an administrator saves restrictions for a platform at
  an institution, enrollment and launch there stay blocked until every name
  is reported and `Verified` is true; with none saved, nothing is
  restricted. `Reference` is stored and sent back on
  each enrollment as the `restriction_reference` option: to
  `CreateEnrollment`, and to `ChangeEnrollmentState` when it makes an
  enrollment active.
- **Enrollment roles.** A connector whose platform gives enrollments roles
  makes or keeps an enrollment active only under `restriction_reference`. If
  the platform can't change an enrollment's role (Canvas), the connector
  concludes the student enrollment, never deletes it, so its history stays,
  and enrolls the student again under the reference; it returns the new
  enrollment, whose ID the workflow records in place of the old one.
  `CreateEnrollment` does the same with a student enrollment the student
  already has, made outside UnlockEd or not: an inactive one under the
  reference is reactivated, and a pending invitation nobody has used is
  deleted, having no history, and replaced. A retry
  after the conclude only enrolls; a concluded enrollment is never made
  active again. When the student also teaches, designs or observes the
  course, it changes nothing and returns `ErrStaffEnrollment`, which staff
  resolve on the platform. `ChangeEnrollmentState` returns
  `ErrEnrollmentNotFound` for an enrollment the platform no longer has.
- **Setup checks.** `CheckConfiguration` runs after every settings save
  and daily, so it must only read and stay light. A connector with an
  `OrgDirectory` gets the mapped org units in the `mapped_org_unit_ids`
  option and should check those instead of the whole directory.
- **Launch.** `LaunchStudent` must return a URL on the platform's saved
  resident-facing origin; any other destination is refused. A platform
  that signs residents in with SAML is launched by the service instead.
- **Reactivation.** `ChangeEnrollmentState` to `active` with a `RoleID`
  must refuse an enrollment without that role (`ErrEnrollmentRole`), and
  answer `ErrEnrollmentNotFound` for one the platform no longer has, so the
  workflow enrolls again.
- **Progress.** `ReadProgress` must set `Completed` and `Total` for the
  workflow to show progress; otherwise it shows progress as unavailable.
