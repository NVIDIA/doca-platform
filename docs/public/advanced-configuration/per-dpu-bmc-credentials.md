---
title: "Per-DPU BMC Credentials"
---

[[_TOC_]]

By default, DPF in Zero Trust mode uses a single shared secret (`bmc-shared-password`) to authenticate with the BMC on every DPU in a
namespace. The per-DPU BMC credentials feature allows each DPUDevice to reference its own secret containing a unique
BMC password via `DPUDevice.spec.bmcCredentialSecretName`. When set, the per-device password takes precedence over the
shared one.

# How DPF selects the BMC password

DPF resolves the BMC password independently for each DPUDevice:

* If `spec.bmcCredentialSecretName` is set, DPF uses the password from that secret for **all** password-based BMC
  authentication on that DPU, and the shared password is not used for it (even if the `bmc-shared-password` secret
  exists).
* If `spec.bmcCredentialSecretName` is not set, DPF falls back to the shared `bmc-shared-password` secret.

The two modes coexist within a namespace: some DPUs can use per-device credentials while others use the shared
password.

## Accounts the password is applied to

The resolved password is written to every BMC account DPF manages, so that none of them is left on the BMC factory
default:

* The Redfish user, `root` on BlueField-3 and `admin` on BlueField-4.
* On BlueField-4, the ssh-only `service` account. BMC firmware that does not expose this account is tolerated: DPF
  logs the failure and continues.

Since the same password is applied to both accounts on BlueField-4, it must satisfy the account policy of both — in
particular the BMC's minimum password length of 13 characters. A rejected password fails with an error naming the
account and quoting the BMC's own reason, and is reported as `BMCCredentialsReady=False` with reason
`BMCAuthenticationFailed`.

This hardening runs right after the [BMC factory reset](bmc-factory-reset.md) performed while the DPUDevice is
initialized, which returns every account to the factory default password.

## Onboarding modes and the shared password

How a DPU first obtains its credential depends on how its DPUDevice is created.

### Auto-discovery (DPUDiscovery)

When [`DPUDiscovery`](../developer-guides/api/dpudiscovery.md) scans a BMC IP range, it authenticates to
each BMC using the shared `bmc-shared-password` secret and creates a DPUDevice **without**
`spec.bmcCredentialSecretName`. DPUs onboarded this way therefore start on the shared password. To move such a DPU to
a unique password afterwards, set `spec.bmcCredentialSecretName`; DPF treats this as a
[rotation](#password-rotation) from the shared password to the per-device one.

Because the discovery crawler always authenticates with the shared password, the `bmc-shared-password` secret is
**required** whenever `DPUDiscovery` is used.

### Declarative creation

If you create the DPUDevice yourself with both `spec.bmcIp` and `spec.bmcCredentialSecretName` set before discovery
reaches that BMC, DPF authenticates to the BMC directly with the per-device password (changing it from the BMC
default if necessary). In this case the shared password is not used for that DPU. `DPUDiscovery` skips any BMC IP
that already belongs to a DPUDevice, so a pre-declared device is not overridden.

# Creating a Per-DPU Credential secret

Create a Kubernetes secret in the same namespace as the DPUDevice. The secret must contain a `password` key with the
BMC credential value and should be created with `immutable: true`.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-dpu-bmc-v1
  namespace: dpf-operator-system
type: Opaque
immutable: true
stringData:
  password: <bmc-password>
```

> [!IMPORTANT]
> If the secret is not created with `immutable: true`, DPF sets it to immutable after reading the password. This
> enforces the rotation model where a new secret with a different name is required for password changes.

# Assigning a Credential to a DPUDevice

Set `spec.bmcCredentialSecretName` on the DPUDevice to the name of the secret:

```yaml
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUDevice
metadata:
  name: my-dpu
  namespace: dpf-operator-system
spec:
  bmcCredentialSecretName: my-dpu-bmc-v1
  bmcIp: 10.0.110.122
```

When this field is set, DPF uses the password from the referenced secret for all BMC authentication operations on that
DPU. If the field is not set, DPF falls back to the shared `bmc-shared-password` secret.

> [!IMPORTANT]
> A per-device credential secret must be referenced by only one DPUDevice. Sharing the same
> `bmcCredentialSecretName` across devices is not allowed. If a second DPUDevice references a secret that is already
> in use, DPF sets `BMCCredentialsReady=False` with reason `SharedCredentialSecretNotAllowed` on that device and
> does not use the credential. A device that already adopted the secret in status keeps working. The blocked device
> is requeued periodically and recovers once the conflicting reference is removed. The shared `bmc-shared-password`
> secret is the only credential that may be used by multiple devices.

> [!NOTE]
> When `bmcCredentialSecretName` is set but the secret is missing or invalid, DPF reports an error rather than falling
> back to the shared password.

# Password Rotation

To rotate a DPU's BMC password:

1. Create a new immutable secret with a different name containing the new password (see
   [Creating a Per-DPU Credential secret](#creating-a-per-dpu-credential-secret)).
2. Update `spec.bmcCredentialSecretName` on the DPUDevice to reference the new secret.
3. DPF detects that `spec.bmcCredentialSecretName` differs from `status.bmcCredentialSecretName`, authenticates to
   the BMC and updates the password to the new one.
4. Wait for `status.bmcCredentialSecretName` to match the spec value. If the old secret has a `uefiPassword`, copy
   that password to a safe place first: the UEFI keeps it until the DPU's next reboot, and a lost BlueField-4 UEFI
   password cannot be recovered. Keep the copy until the UEFI menu accepts the new `uefiPassword`. Then delete the
   old secret. If the new secret has no `uefiPassword`, the UEFI keeps the old password (see [Rotating the UEFI
   password](#rotating-the-uefi-password)): keep the copy and the old secret for as long as it is the UEFI password.
   DPF keeps that secret protected, so deleting it would leave it `Terminating`.

> [!NOTE]
> DPF places a finalizer on the active credential secret, so deletion is blocked until the controller has finished
> the rotation and moved to the new secret. See [Secret Protection](#secret-protection) for details. When the DPU
> UEFI still holds the old secret's `uefiPassword`, the old secret stays protected until the UEFI holds another
> secret's `uefiPassword`: normally until the DPU's next reboot applies the new one, and for as long as the new secret
> has no `uefiPassword` (see [Rotating the UEFI password](#rotating-the-uefi-password)).

# Mode Switching

## Shared to Per-Device (Allowed)

Setting `spec.bmcCredentialSecretName` on a DPUDevice that was previously using the shared password is treated as a
password rotation from the shared password to the per-device one.

## Per-Device to Shared (Not Allowed)

Switching from a per-device credential back to shared mode is not allowed. If the DPUDevice status shows a per-device
credential and the spec is changed to remove `bmcCredentialSecretName` (or set it to `bmc-shared-password`), DPF sets
`BMCCredentialsReady=False` with reason `ModeSwitchNotAllowed` and does not perform any BMC operations.

To return to shared mode, delete the DPUDevice and recreate it without `bmcCredentialSecretName`.

# DPU UEFI Menu Password

A BlueField DPU ships with a factory UEFI menu password (`bluefield` on BlueField-3, none on BlueField-4), and anyone
who reaches the DPU console during a boot can open the UEFI menu with it. To have DPF set the UEFI password, add an
optional `uefiPassword` key next to `password` in the BMC credential secret the DPUDevice uses:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-dpu-bmc-v1
  namespace: dpf-operator-system
type: Opaque
immutable: true
stringData:
  password: <bmc-password>
  uefiPassword: '<uefi-password>'
```

* The key works the same way in `bmc-shared-password`. Without it, or with an empty value, DPF does not change the
  UEFI password, so existing secrets and upgrades are not affected.
* DPF sets the UEFI password only in a zero-trust deployment.
* Follow the UEFI password rules of your platform, for BlueField-3 the BlueField BSP's
  [Default Passwords and Policies](https://networking-docs.nvidia.com/bsp/latest/default-passwords-and-policies).
  DPF checks only that `uefiPassword` can be typed in the UEFI menu, and reports `UEFIPasswordInvalid` otherwise.
* DPF expects the factory password when it first sets the UEFI password. If the UEFI password was already changed
  another way, for example in the UEFI menu, reset it first (see [Recovery and deletion](#recovery-and-deletion)),
  or the change fails.

> [!WARNING]
> Do not edit `uefiPassword` in place in `bmc-shared-password`: DPF does not notice the edit, and its next change
> fails. To change the UEFI password, move the DPUs to per-device secrets. If you edited it by mistake, put the old
> value back.

## How DPF applies the password

DPF sends the change to the BMC together with the BMC password, on a new DPUDevice and after each rotation. The
DPU's next reboot applies it; DPF never reboots the DPU for it.

The `UEFIPasswordReady` condition of the DPUDevice reports the result. It is not an input to `Ready`, and a failure
never blocks provisioning. While DPF cannot reach the BMC, the condition keeps its last value.

| Status    | Reason                       | Meaning                                                                         |
|-----------|------------------------------|---------------------------------------------------------------------------------|
| `True`    | `UEFIPasswordApplied`        | A reboot applied the change                                                     |
| `True`    | `UEFIPasswordSkipped`        | No `uefiPassword`, or DPF does not manage the UEFI password of this DPU         |
| `Unknown` | `Pending`                    | The change waits for the DPU's next reboot                                      |
| `False`   | `UEFIPasswordRejected`       | BlueField-4: the BMC refused the change, for example for a wrong current password |
| `False`   | `UEFIPasswordUnsupported`    | The BMC firmware cannot change the UEFI password                                |
| `False`   | `UEFIPasswordSecretNotFound` | The secret with the current or the new password is gone                         |
| `False`   | `UEFIPasswordInvalid`        | `uefiPassword` cannot be typed in the UEFI menu, so DPF did not send it         |
| `False`   | `UEFIPasswordChangeFailed`   | Any other failure. The message has the details                                  |

The DPUDevice status shows where the change is:

* `status.uefiPasswordSecretName`: the secret whose `uefiPassword` the UEFI holds.
* `status.uefiPasswordStagedSecretName`: the secret whose `uefiPassword` waits for the DPU's next reboot.
* `status.uefiPasswordStagedLastBootTime`: the DPU's last boot time when DPF sent that change, which DPF uses to see
  the reboot.

DPF also records Events on the DPUDevice: `UEFIPasswordStaged` when it sends a change, `UEFIPasswordApplied` after
the reboot, and a Warning when a change fails.

## Rotating the UEFI password

A [rotation](#password-rotation) to a secret with another `uefiPassword` changes the UEFI password at the DPU's next
reboot. Until then, DPF keeps its finalizer on the old secret, so an old secret you delete stays `Terminating`.

* With the same `uefiPassword` in the new secret, DPF sends nothing.
* With no `uefiPassword` in the new secret, DPF stops changing the UEFI password, and the secret that holds the
  current one stays protected.
* On BlueField-4, a second rotation before the reboot waits for one more reboot.

## UEFI password keys in bf.cfg

While DPF manages a DPU's UEFI password, it leaves the DPUFlavor's `UEFI_PASSWORD`, `NEW_UEFI_PASSWORD` and
`CTL_DELETE_UEFI_PASSWORD` entries out of that DPU's bf.cfg, so that the OS installation does not change the password,
and records a `UEFIPasswordBFCfgKeysRemoved` Warning Event on the DPU. A custom bf.cfg template must not set these
keys.

## Known issues

* **BlueField-3 does not report a refused password.** A wrong current password, a password that breaks the rules, or
  a reused one is refused silently at the reboot, and DPF still reports `UEFIPasswordApplied`.
* **BlueField-3 shows the passwords until the reboot.** While a change waits, the BMC's BIOS settings show the current
  and the new UEFI password.
* **On BlueField-3, a BFB that updates the UEFI firmware drops a waiting change**, and DPF still reports
  `UEFIPasswordApplied`.
* **On BlueField-4, do not change the UEFI password outside DPF while a change waits.** If the BMC refuses that change,
  it also cancels DPF's change.
* **On BlueField-4, keep the previous password after a `UEFIPasswordOutcomeUnknown` Warning**, which means the BMC's
  answer was lost, until the UEFI menu accepts the new one after the reboot: a lost BlueField-4 UEFI password cannot
  be recovered.
* **On BlueField-4, a change sent while the DPU boots can show as applied one reboot early.**

## Recovery and deletion

Deleting a DPU or a DPUDevice does not reset the UEFI password, so keep the password. On BlueField-3, the BSP's
`EnrollKeysCap` capsule, run from the DPU OS, resets it to `bluefield`. On BlueField-4, only the UEFI menu can clear
it, with the current password.

# Monitoring Credential Health

The DPUDevice reports credential status through the `BMCCredentialsReady` condition:

| Condition                   | Reason                              | Meaning                                                              |
|-----------------------------|-------------------------------------|--------------------------------------------------------------------- |
| `BMCCredentialsReady=True`  | `Success`                           | Credential secret is valid and authentication succeeded              |
| `BMCCredentialsReady=False` | `CredentialsSecretNotFound`         | The referenced secret does not exist                                 |
| `BMCCredentialsReady=False` | `CredentialsSecretInvalid`          | The secret exists but is malformed (missing or empty `password` key) |
| `BMCCredentialsReady=False` | `BMCAuthenticationFailed`           | The password was rejected by the BMC                                 |
| `BMCCredentialsReady=False` | `ModeSwitchNotAllowed`              | Attempted to switch from per-device to shared mode                   |
| `BMCCredentialsReady=False` | `SharedCredentialSecretNotAllowed`  | Device references a per-device secret already used by another DPUDevice |

Check the `BMCCredentialsReady` condition on the DPUDevice status to diagnose issues.

# Secret Protection

DPF adds a finalizer (`provisioning.dpu.nvidia.com/bmc-credential`) to per-device credential secrets to prevent
accidental deletion while a DPUDevice depends on them. The finalizer is automatically removed when:

* The DPUDevice is deleted.
* The credential is rotated to a new secret (the finalizer moves from the old secret to the new one). While the DPU
  UEFI holds the old secret's `uefiPassword`, or a change to it waits for a reboot, the old secret keeps the
  finalizer until the UEFI holds another secret's `uefiPassword`, normally after the DPU's next reboot. If the new
  secret has no `uefiPassword`, the old secret keeps the finalizer until a later rotation sets another `uefiPassword`
  or the DPUDevice is deleted.

# Limitations

* Each per-device credential secret (`spec.bmcCredentialSecretName`) can be used by only one DPUDevice. A device
  that shares a secret already adopted by another device is rejected with `SharedCredentialSecretNotAllowed`; the
  established owner keeps working. A secret also counts as used while another DPUDevice's status names it, or while
  that DPUDevice's UEFI password comes from it. Only `bmc-shared-password` may be shared.
* The shared `bmc-shared-password` secret cannot currently be globally disabled. It remains the credential used by
  `DPUDiscovery` and the fallback for any DPUDevice without `spec.bmcCredentialSecretName`. Per-device credentials
  are an override applied per DPUDevice, not a cluster-wide replacement of the shared password.
* Auto-discovery (`DPUDiscovery`) cannot onboard a DPU directly onto a unique password; discovered DPUs start on the
  shared password. They can keep using it, or be rotated to a per-device credential afterwards. Onboarding directly
  with a unique password is only possible through [declarative creation](#declarative-creation).
