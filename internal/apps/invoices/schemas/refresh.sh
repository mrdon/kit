#!/usr/bin/env bash
# Rebuilds core_ops.json from a running invoicing core's GET /v1/operations.
# Kit hands these input schemas to the model unchanged; refresh when the core
# adds or changes a field of an operation Kit exposes.
#
#   internal/apps/invoices/schemas/refresh.sh https://invoices.example.com
#
# Keeps only the operations Kit uses, drops "null" from union types (the
# models read a plain type more reliably), and removes mark_delivered's
# base64 photo fields, which a chat model can't produce.
set -euo pipefail

base=${1:?usage: refresh.sh <core base url>}
out=$(dirname "$0")/core_ops.json
want='["whoami","get_setup_status","search_customers","get_customer","upsert_customer","list_products",
"get_effective_prices","quote_invoice","create_draft_invoice","update_draft_invoice","issue_invoice",
"get_invoice","list_invoices","mark_delivered","render_batch_pdf","record_payment","apply_payment",
"get_customer_credit","ar_summary","list_attention","request_customer_document","list_approvals",
"get_approval","wait_for_approval","list_principals"]'

curl -fsS "${base%/}/v1/operations" | jq -S --argjson want "$want" '
  def norm: walk(if type == "object" and (.type | type) == "array"
                 then .type = ((.type - ["null"]) | if length == 1 then .[0] else . end)
                 else . end);
  .data.operations
  | map(select(.name as $n | $want | index($n)))
  | map({key: .name, value: {write: .write, description: .description,
         input_schema: (.input_schema | norm | del(.["$schema"], .["$id"]) | .properties //= {})}})
  | from_entries
  | .mark_delivered.input_schema.properties |= del(.proof_photo_base64, .proof_content_type)
' >"$out"
echo "wrote $out"
