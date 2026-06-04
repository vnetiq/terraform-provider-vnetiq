# AWS quickstart

End-to-end Terraform example: allocate a non-overlapping CIDR via
[`vnetiq_allocation`](../../docs/resources/allocation.md), feed it
straight into an `aws_vpc`, and get a tagged VPC at a CIDR that's
guaranteed not to overlap anything else in the reservation.

## Before you run `terraform apply`

The most-hit pilot pitfall is **AWS VPC quota**. The VNet IQ allocation
succeeds before the AWS VPC is created, so a quota miss leaves an
orphaned allocation in your state file. Run these three checks first
and you'll never see that failure mode.

### 1. Confirm your AWS region has room for one more VPC

```sh
aws ec2 describe-vpcs --region us-east-1 --query 'length(Vpcs)' --output text
```

The default soft quota is **5 VPCs per region**, including the default
VPC. If you're at the limit, you have two options:

- **Request a quota increase** in the AWS console:
  Service Quotas → AWS services → Amazon VPC → "VPCs per Region"
  → Request quota increase. Approval is usually same-day.
- **Delete an unused VPC** first. The default VPC counts toward the
  quota; if you don't use it, deleting it frees a slot immediately.

### 2. Confirm your AWS credentials are loaded

```sh
aws sts get-caller-identity
```

Should print your account ID, IAM principal ARN, and user ID. If it
prompts for input or errors, set `AWS_PROFILE` or `AWS_ACCESS_KEY_ID`
+ `AWS_SECRET_ACCESS_KEY` before continuing.

### 3. Confirm your VNet IQ token is loaded and has the right scopes

Presence check first — **do not echo any part of the token itself**
(pasted tokens become public git history):

```sh
test -n "$VNETIQ_API_TOKEN" && echo "VNETIQ_API_TOKEN is set"
```

Then exercise the same `GET /reservations` call the preflight relies
on, which doubles as a scope test:

```sh
curl -fsSL -H "Authorization: Bearer $VNETIQ_API_TOKEN" \
  "https://api.vnetiq.com/v1/orgs/$VNETIQ_ORG_ID/reservations" \
  | head -c 300
```

Scopes the token must carry, by what you intend to run:

| Workflow step                                       | Required scopes                        |
| --------------------------------------------------- | -------------------------------------- |
| The `GET /reservations` preflight above             | `reservations:read`                    |
| `terraform apply` (Create) + `terraform refresh`    | `allocations:create`, `allocations:read` |
| `terraform destroy` (Release)                       | `allocations:release`                  |

For an end-to-end run of this example — preflight, apply, refresh,
destroy — mint a token with **all four**: `reservations:read`,
`allocations:create`, `allocations:read`, `allocations:release`.

## Apply

```sh
export VNETIQ_API_TOKEN=vniq_live_…

terraform init
terraform plan \
  -var "vnetiq_organization_id=$VNETIQ_ORG_ID" \
  -var "vnetiq_reservation_id=$VNETIQ_RESERVATION_ID"
terraform apply \
  -var "vnetiq_organization_id=$VNETIQ_ORG_ID" \
  -var "vnetiq_reservation_id=$VNETIQ_RESERVATION_ID"
```

On a successful apply you'll see two outputs:

- `allocated_cidr` — e.g. `10.43.0.0/24`
- `vpc_id` — the AWS VPC ID

Within ~30–60 s of the next VNet IQ sync of your AWS connection, the
allocation flips from `allocated` → `fulfilled` (it now points at the
observed VPC). `terraform refresh` after that point will show no
drift.

## Recovery: `aws_vpc` failed after the allocation succeeded

If you see something like:

```
Error: creating EC2 VPC: VpcLimitExceeded: The maximum number of VPCs has been reached.
```

the VNet IQ allocation already landed (status `allocated`) but no AWS
VPC was created. The fix is one command:

```sh
terraform destroy \
  -var "vnetiq_organization_id=$VNETIQ_ORG_ID" \
  -var "vnetiq_reservation_id=$VNETIQ_RESERVATION_ID"
```

This calls the VNet IQ API to release the allocation cleanly, which
puts the CIDR back in the reservation's free pool. After that, fix
the AWS quota (see the pre-flight check above) and re-run
`terraform apply`.

**Do NOT delete the allocation directly via the VNet IQ UI or API**
when an `aws_vpc` create has failed mid-apply. Doing so leaves your
Terraform state pointing at an allocation that no longer exists, and
the next `terraform plan` will fail at the refresh step with a "not
found" error. Always go through `terraform destroy` so state stays
in sync.

## What this example deliberately does NOT do

- It does not create subnets or route tables. The point is to show
  the allocation → VPC handoff; once you have the VPC, your existing
  subnet HCL takes over.
- It does not set up a sync connection to VNet IQ. The PR7
  reconciler that flips `allocated` → `fulfilled` runs against
  whatever AWS connection you've already attached to your org in
  the VNet IQ UI.
- It does not set `idempotency_key` on the allocation — the provider
  generates one automatically. Don't try to set it manually; it's a
  read-only field.
