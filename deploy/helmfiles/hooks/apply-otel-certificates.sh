#!/usr/bin/env bash

#  2026 NVIDIA CORPORATION & AFFILIATES
#
#  Licensed under the Apache License, Version 2.0 (the License);
#  you may not use this file except in compliance with the License.
#  You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
#  Unless required by applicable law or agreed to in writing, software
#  distributed under the License is distributed on an AS IS BASIS,
#  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#  See the License for the specific language governing permissions and
#  limitations under the License.

# Creates a cert-manager self-signed serving certificate for the management
# cluster OpenTelemetry Collector's TLS OTLP receivers. All node InternalIPs
# are added as IP SANs because DPU clusters reach the receivers via NodePorts
# on any management cluster node.
# DPUCLUSTER_VIP keeps the legacy single-VIP input. OTEL_GATEWAY_IPS and
# OTEL_GATEWAY_DNS_NAMES add whitespace-separated gateway addresses.

set -euo pipefail

NAMESPACE="${1:-dpf-operator-system}"
CERTIFICATE_NAME="otel-gateway-server-tls"

NODE_IPS="$(kubectl get nodes -o jsonpath='{range .items[*]}{range .status.addresses[?(@.type=="InternalIP")]}{.address}{"\n"}{end}{end}')"
if [[ -z "${NODE_IPS}" ]]; then
	echo "No node InternalIPs found for the ${CERTIFICATE_NAME} certificate IP SANs" >&2
	exit 1
fi

# Quote each whitespace-separated value as a YAML string and remove duplicates.
yaml_list() {
	printf '%s\n' "$@" \
		| tr -s '[:space:]' '\n' \
		| sed -e '/^$/d' -e "s/'/''/g" -e "s/.*/    - '&'/" \
		| sort -u
}

IP_SANS="$(yaml_list "${NODE_IPS}" "${DPUCLUSTER_VIP:-}" "${OTEL_GATEWAY_IPS:-}")"
DNS_SANS="$(yaml_list \
	"opentelemetry-collector" \
	"opentelemetry-collector.${NAMESPACE}" \
	"opentelemetry-collector.${NAMESPACE}.svc" \
	"opentelemetry-collector.${NAMESPACE}.svc.cluster.local" \
	"${OTEL_GATEWAY_DNS_NAMES:-}")"

kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -

kubectl apply -f - << EOF
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: otel-gateway-selfsigned-issuer
  namespace: ${NAMESPACE}
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: ${CERTIFICATE_NAME}
  namespace: ${NAMESPACE}
spec:
  dnsNames:
${DNS_SANS}
  ipAddresses:
${IP_SANS}
  issuerRef:
    kind: Issuer
    name: otel-gateway-selfsigned-issuer
  secretName: ${CERTIFICATE_NAME}
EOF

echo "Waiting for certificate: ${NAMESPACE}/${CERTIFICATE_NAME}"
kubectl wait --for=condition=Ready --timeout=300s "certificate/${CERTIFICATE_NAME}" -n "${NAMESPACE}"
