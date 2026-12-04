# operation-reconciliation Specification

## Purpose
Give the owner of a state directory an explicit, auditable way to settle durable write-operation records whose outcome could not be proven, without ever replaying a remote write or hiding an unresolved record.

## Requirements

### Requirement: Reconciliation is explicit and read-only by default

The CLI MUST provide `qrypt core ops reconcile` for pending write-operation records. Without an explicit opt-in, the command MUST only read records and current filesystem facts and MUST NOT modify records, execute remote writes, or change task state. The command MUST report, for every examined record, its operation ID, kind, target, current state, and the outcome it would settle (applied, absent, unobservable, or in-flight), in human-readable and `--json` form.

#### Scenario: Dry run reports without writing

- **WHEN** an operator runs `qrypt core ops reconcile` and at least one record is pending
- **THEN** the command reports each record and its would-be outcome
- **AND** no record file, remote object, or task changes

#### Scenario: Nothing pending

- **WHEN** an operator runs `qrypt core ops reconcile` with no pending records
- **THEN** the command reports an empty result and exits successfully

### Requirement: Applying reconciliation settles only verified records

With `--apply`, the command MUST settle a record only when its postcondition can be verified from observable state: an applied record becomes `completed` with a recorded recovery result, and a provably absent record becomes retryable `absent`. Records that remain unobservable MUST stay `reconciliation_required`; records whose operation ID is currently in flight MUST be skipped. Applying MUST NOT issue a remote write and MUST be idempotent across repeated runs.

#### Scenario: Verified applied record is completed

- **WHEN** the reconciliation checks a started record whose postcondition holds
- **THEN** `--apply` records it as completed with a recovery note
- **AND** does not execute the remote write again

#### Scenario: Unprovable record stays pending

- **WHEN** a record's postcondition cannot be observed
- **THEN** `--apply` leaves it `reconciliation_required`
- **AND** reports it as unresolved

#### Scenario: In-flight record is skipped

- **WHEN** a pending record's operation ID is being executed by the running Core
- **THEN** reconciliation reports it as in-flight and does not settle it

### Requirement: Unresolved records can be abandoned explicitly

The command MUST allow an operator to explicitly abandon a `reconciliation_required` record. Abandoning MUST require the explicit operation ID, MUST move the record to a terminal abandoned state with an audit note (time and operator-provided reason when given), MUST remove it from pending counts, MUST keep it queryable, and MUST NOT delete it through automatic retention. Abandoning an absent or completed record MUST be rejected.

#### Scenario: Abandon a stuck record

- **WHEN** an operator explicitly abandons a `reconciliation_required` operation ID
- **THEN** the record becomes terminal abandoned with the note
- **AND** it no longer appears in pending counts but remains queryable

#### Scenario: Abandon requires a reconciliation record

- **WHEN** an operator tries to abandon a completed or absent record
- **THEN** the command rejects the request
- **AND** the record is unchanged
