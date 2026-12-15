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

set -euo pipefail

# Reuse kubectl's built-in Kustomize to patch only the collector Service.
dir="$(mktemp -d)"
trap 'rm -rf "${dir}"' EXIT

cat > "${dir}/resources.yaml"
cat > "${dir}/kustomization.yaml" << 'EOF'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - resources.yaml
patches:
  - target:
      version: v1
      kind: Service
      name: opentelemetry-collector
    patch: |
      - op: add
        path: /spec/ipFamilyPolicy
        value: PreferDualStack
EOF

kubectl kustomize "${dir}"
