# Custom Field Types

This document describes how to configure custom GitHub Project field types
beyond the built-in Status, Priority, and Size fields.

## Overview

`nightgauge project add <N>` sets custom GitHub Project fields from an issue's
labels, using the `project.custom_fields` mapping in `.nightgauge/config.yaml`.
This enables teams to sync custom fields like:

- **Component/Team assignment** (e.g., `component:frontend`,
  `component:backend`)
- **Customer/Account tags** (e.g., `customer:acme-corp`)
- **Release version targets** (e.g., `release:v2.0`)
- **Effort estimates** (number fields)

## Quick Start

### 1. Add Custom Field Configuration

Edit `.nightgauge/config.yaml` to add your custom fields:

```yaml
project:
  number: 1
  id: "PVT_..."

  # Built-in fields (unchanged)
  status_field_id: "PVTSSF_..."
  priority_field_id: "PVTSSF_..."
  size_field_id: "PVTSSF_..."

  # Custom fields configuration
  custom_fields:
    - name: "Component"
      field_id: "PVTSSF_..."
      label_prefix: "component"
      type: "single_select"
      mappings:
        frontend: "Frontend"
        backend: "Backend"
        infra: "Infrastructure"
```

### 2. Discover Field IDs

List the board's fields with `gh`. Copy the field's exact name into `name`, its
ID into `field_id`, and use its option names (not IDs) as `mappings` values:

```bash
gh project field-list 1 --owner your-org --format json \
  | jq '.fields[] | select(.name == "Component")'
```

`nightgauge config init --owner your-org --project 1 --force` fills in the IDs
of the standard fields (Status, Priority, Size); custom fields are added by
hand.

### 3. Create Labels

Create labels matching your configuration:

```bash
# Create component labels
gh label create "component:frontend" --description "Frontend component"
gh label create "component:backend" --description "Backend component"
gh label create "component:infra" --description "Infrastructure component"
```

### 4. Add an Issue to the Board

```bash
# Label the issue and add it to the board
gh issue edit 42 --add-label "component:frontend"
nightgauge project add 42
```

`nightgauge project add` adds the issue, sets the standard fields, then sets
each custom field a label maps to; see [Label → Field Sync](#label--field-sync).

## Configuration Schema

### config.yaml Extension

```yaml
project:
  # ... existing configuration ...

  # Custom fields configuration (array)
  custom_fields:
    # Single select field example
    - name: "Component" # GitHub Project field name; writes look the field up by it
      field_id: "PVTSSF_..." # GraphQL field ID (required; kept for reference)
      label_prefix: "component" # Creates labels like component:frontend
      type: "single_select" # Field type
      mappings: # Label suffix → Field option value
        frontend: "Frontend" # component:frontend → "Frontend"
        backend: "Backend" # component:backend → "Backend"
        infra: "Infrastructure" # component:infra → "Infrastructure"

    # Text field example (no mappings needed)
    - name: "Customer"
      field_id: "PVTF_..."
      label_prefix: "customer"
      type: "text" # Label suffix synced as text value

    # Number field example
    - name: "Effort"
      field_id: "PVTF_..."
      label_prefix: "effort"
      type: "number" # Labels like effort:5 sync as number 5
```

## Supported Field Types

| Type            | Description                   | Label Format    | Example              |
| --------------- | ----------------------------- | --------------- | -------------------- |
| `single_select` | Single selection from options | `prefix:suffix` | `component:frontend` |
| `text`          | Free-form text                | `prefix:value`  | `customer:acme`      |
| `number`        | Numeric value                 | `prefix:N`      | `effort:5`           |

### Single Select Fields

Single select fields map a label suffix to a field option name. A suffix with
no mapping is used as the option name itself:

```yaml
- name: "Component"
  field_id: "PVTSSF_..."
  label_prefix: "component"
  type: "single_select"
  mappings:
    frontend: "Frontend" # Label suffix → Option name
    backend: "Backend"
    api: "Backend" # Multiple labels can map to same option
```

- **Label → Field**: `component:frontend` label sets field to "Frontend"
- A mapping key is matched exactly first, then case-insensitively
- A suffix that is not an option of the board field fails `project add`

### Text Fields

Text fields sync the label suffix as-is:

```yaml
- name: "Customer"
  field_id: "PVTF_..."
  label_prefix: "customer"
  type: "text"
```

- Label `customer:acme-corp` → Field value "acme-corp"
- Label `customer:big-company` → Field value "big-company"

**Note**: Custom field sync is one-directional (labels → fields only).

### Number Fields

Number fields parse the label suffix as a numeric value:

```yaml
- name: "Effort"
  field_id: "PVTF_..."
  label_prefix: "effort"
  type: "number"
```

- Label `effort:5` → Field value 5
- Label `effort:13` → Field value 13
- `mappings` apply before parsing (`effort:xl` with `xl: "8"` → 8); a value that
  is not a number is skipped with a warning

## Label Prefix Validation

### Reserved Prefixes

The `status:` prefix is reserved and cannot be used for custom fields (Status is
a built-in project board field managed by the pipeline).

`priority:` and `size:` labels may exist in GitHub for legacy compatibility, but
these are **not** used for built-in field mapping — Priority and Size are set
directly as project board fields via GraphQL at issue creation. Do not use
`priority:` or `size:` as custom field label prefixes.

### Conflict Detection

Nightgauge validates that label prefixes don't conflict:

1. **No duplicate prefixes**: Each custom field must have a unique prefix,
   compared case-insensitively (`component` and `Component:` collide)
2. **No reserved prefixes**: Cannot use `status`, `priority`, or `size`
3. **Required fields**: `name`, `field_id` and `label_prefix` must be set, and
   `type` must be `single_select`, `text` or `number`
4. **Fail fast**: `nightgauge project add` validates the configuration when it
   loads it, before any API call, and exits non-zero on an error

```bash
# This configuration will error:
custom_fields:
  - name: "Team"
    label_prefix: "component"    # Conflict!
  - name: "Component"
    label_prefix: "component"    # Same prefix!
```

Error message:

```text
project.custom_fields[1] (Component): label_prefix "component" is already mapped by "Team"
```

## Label → Field Sync

`nightgauge project add <N>` applies the `custom_fields` mapping one way,
labels → fields (#3965):

1. The configuration is loaded and validated before any API call
2. The issue is added to the board, reading its labels
3. Each label `<label_prefix>:<suffix>` (prefix compared case-insensitively)
   resolves to a value: `component:frontend` maps to option "Frontend"
4. Each resolved field is written on the board item, in configuration order

When several labels match one field, the first in byte order wins (uppercase
sorts before lowercase) and the rest
are reported as a warning. A failed field write exits non-zero, as a failed
`--status` write does. `--json` reports the fields set as
`"customFields": [{"field": "Component", "value": "Frontend"}]`.

`project add --bulk` applies the same mapping to each issue it adds (#4079).
An issue whose field write fails counts as failed, and the verb exits
non-zero. `--json` reports each issue's fields under
`"items": [{"issueNumber": 1, "result": "added", "customFields": [...]}]`.

Labels are the source of truth for mapped fields. A mapped field with no
matching label is cleared, and `--json` reports it as
`{"field": "Component", "value": "", "cleared": true}`. A label that matches
but gives an unusable value (a non-number for a `number` field) only warns: the
field is neither set nor cleared. A failed clear fails the issue like a failed
write. A manual board edit to a mapped field is overwritten on the next
`project add`, and each unlabeled mapped field costs one clear mutation per
issue, including on a first add.

Label changes made after an issue is on the board are re-synced
automatically when the VS Code extension's event stream is on
(`autonomous.event_stream_enabled` and a platform sign-in). Each `labeled` or
`unlabeled` event runs `nightgauge project sync-fields <N> --repo <owner/name>`
a few seconds after the last label edit on that issue, so a burst of edits
makes one sync. The verb writes exactly what `project add` would, including
clearing a field whose label was removed, and never adds an issue: an issue
not on the board is ignored. A failed write is logged with the issue number and
the field name, and does not affect other issues.

Without the event stream, re-sync by hand with
`nightgauge project sync-fields <N>` or by re-running `nightgauge project add
<N>` (or `project add --bulk` with the same filters); adding an issue already
on the board only re-reads its labels and re-writes its mapped fields.

## Discovery and Setup

### Discovering Field IDs

Query the project's fields with `gh`; the output includes each field's name,
ID and option names:

```bash
gh project field-list 1 --owner your-org --format json | jq '.fields[] | select(.name == "Component")'
```

### GraphQL Field Types

The init script automatically detects field types:

```graphql
query ($projectId: ID!) {
  node(id: $projectId) {
    ... on ProjectV2 {
      fields(first: 50) {
        nodes {
          ... on ProjectV2SingleSelectField {
            id
            name
            options {
              id
              name
            }
          }
          ... on ProjectV2Field {
            id
            name
            dataType
          }
        }
      }
    }
  }
}
```

## Examples

### Team Assignment

Assign issues to teams using a Component field:

```yaml
custom_fields:
  - name: "Component"
    field_id: "PVTSSF_abc123"
    label_prefix: "team"
    type: "single_select"
    mappings:
      frontend: "Frontend Team"
      backend: "Backend Team"
      platform: "Platform Team"
      devops: "DevOps Team"
```

Labels: `team:frontend`, `team:backend`, `team:platform`, `team:devops`

### Release Targeting

Track target release versions:

```yaml
custom_fields:
  - name: "Release"
    field_id: "PVTSSF_def456"
    label_prefix: "release"
    type: "single_select"
    mappings:
      v1.0: "v1.0"
      v1.1: "v1.1"
      v2.0: "v2.0"
      backlog: "Backlog"
```

Labels: `release:v1.0`, `release:v2.0`, `release:backlog`

### Customer Tracking

Track customer-specific issues:

```yaml
custom_fields:
  - name: "Customer"
    field_id: "PVTF_ghi789"
    label_prefix: "customer"
    type: "text"
```

Labels: `customer:acme-corp`, `customer:big-bank`, `customer:startup-xyz`

### Story Points (Effort)

Track effort estimates:

```yaml
custom_fields:
  - name: "Story Points"
    field_id: "PVTF_jkl012"
    label_prefix: "points"
    type: "number"
```

Labels: `points:1`, `points:2`, `points:3`, `points:5`, `points:8`, `points:13`

## Troubleshooting

### Field Not Syncing

1. **Check field ID**: Verify the field_id matches the GraphQL ID

   ```bash
   gh project field-list 1 --owner your-org --format json
   ```

2. **Check label format**: Labels must match `prefix:suffix` exactly
   - Correct: `component:frontend`
   - Wrong: `component: frontend` (space)
   - Wrong: `component-frontend` (hyphen instead of colon)

3. **Check mappings**: For single_select, verify the mapping exists

   ```yaml
   mappings:
     frontend: "Frontend" # Label suffix "frontend" → Option "Frontend"
   ```

4. **Check the field on the board**:
   ```bash
   gh project item-list 1 --owner your-org --format json | jq '.items[] | select(.content.number == 42)'
   ```

### Option Not Found

If `project add` fails with `option "X" not found for field "Y"`:

1. List the field's current options, then correct the `mappings` value in
   `config.yaml` or the option name on the board:

   ```bash
   gh project field-list 1 --owner your-org --format json | jq '.fields[] | select(.name == "Component")'
   ```

2. Check the project field options match your configuration

3. Verify option names match; a single case-insensitive match is accepted with
   a warning, and two case variants of one name are refused as ambiguous

### Prefix Conflict Errors

If you see a prefix conflict error:

1. Check for duplicate prefixes in custom_fields
2. Ensure no custom field uses reserved prefixes (status, priority, size)
3. Remove or rename conflicting fields

## Best Practices

1. **Use descriptive prefixes**: `team:`, `release:`, `customer:` are clear
2. **Keep mappings simple**: Avoid complex suffix-to-option relationships
3. **Document your fields**: Add comments in config.yaml explaining each field
4. **Create labels first**: Ensure labels exist before relying on the sync

## Related Documentation

- [Configuration Reference](./CONFIGURATION.md) - Full config.yaml schema
- [Architecture](./ARCHITECTURE.md) - Deterministic vs probabilistic design
- [Security](../standards/security.md) - Input validation requirements

---

## Author

nightgauge
