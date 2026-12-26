# Restoring etcd backups with API server encryption enabled

Status: draft. There is no implementation at this time.

This document uses ASD Simplified Technical English (ASD-STE100).

## Summary

You can enable encryption at rest on the API servers. When you do this, `cluster-restore.sh`
can restore an etcd snapshot with encryption keys that are different from the keys of
the running kube-apiserver. The result depends on the number of key rotations after the
backup. Some objects can become unreadable, or no secret or configmap can be read.

This document describes the failures and the related library-go rules. It also gives a
solution, the **rollback**:

1. Stop all kube-apiservers before the restored etcd starts to serve data.
2. Start one kube-apiserver on the restore node with the encryption config from the time
   of the backup.

The rollback discards the keys from after the backup. No API server used these keys to
write the restored data. Thus, the keys that the cluster knows agree with the data again.
Then library-go continues the usual key rotations.

## Motivation

There are two bug reports. Each bug occurs each time that you use the documented restore
procedure:

* [OCPBUGS-142084](https://redhat.atlassian.net/browse/OCPBUGS-142084) (4.21):
  * After a key rotation and a restore, kube-apiserver continues to write with the key from
    after the backup. This key is not in the cluster.
  * The next revision from the operator does not have this key. kube-apiserver goes into a
    crash loop on the objects that it wrote with this key.
  * A workaround was to stop all kube-apiservers and to start the kube-apiserver from the
    backup. This workaround failed when the node client CA changed between the backup and
    the restore. The nodes could not authenticate.
* [OCPBUGS-104617](https://redhat.atlassian.net/browse/OCPBUGS-104617) (4.18):
  * The backup was older than the rotation interval of 7 days.
  * The key controller made a key with the same ID but with different key material.
  * The restore node could not decrypt the data from the other nodes
    (`cipher: message authentication failed`,
    `no matching key was found for the provided AES transformer`).
  * The encryption controllers stopped with `APIServerRevisionNotConverged`.
  * During the outage, the revision pruner deleted the revision directories that the
    healthy nodes used.
  * To recover, the team changed the key secret and the config on disk manually. Then
    they disabled and enabled encryption again.

At this time, the restore documentation and `cluster-restore.sh` do not mention encryption.

## Background

### How library-go manages encryption keys

The encryption controllers in `library-go/pkg/operator/encryption` run in three operators:
kube-apiserver, openshift-apiserver and authentication. For each component, these rules
apply:

* **Key secrets:**
  * The key secrets are in `openshift-config-managed`, with the name
    `encryption-key-<component>-<keyID>`.
  * Each key secret has the label
    `encryption.apiserver.operator.openshift.io/component=<component>`.
  * The data key `encryption.apiserver.operator.openshift.io-key` contains the raw key
    material.
  * Annotations record the mode (`aescbc`, `aesgcm`, `identity`, `KMS`), the migration
    state (`migrated-timestamp`, `migrated-resources`) and the reason for the key.
* **Key IDs only increase.** The newest key is the write key. The key ID is the provider
  name in the `EncryptionConfiguration`. Each value in etcd starts with this ID, for
  example `k8s:enc:aescbc:v1:3:`.
* **A new key is a read key on all nodes before it becomes the write key.** The state
  controller first adds the new key only for read operations. A later revision makes it
  the write key. Thus, all API servers can read data that any API server wrote.
* **The desired config:** The state controller calculates the desired config. It writes
  the config to `openshift-config-managed/encryption-config-<component>`. Then a sync
  copies the config into the operand namespace as `encryption-config`.
* **The path of the config to the API server is different for each component:**

  | Component | Encrypts | Runs as | Requests come | Storage | Encryption config comes from |
  |-----------|----------|---------|---------------|---------|------------------------------|
  | kube-apiserver | secrets, configmaps | static pod | directly | etcd, directly | A revision copy in `openshift-kube-apiserver/encryption-config-<revision>`. The installer puts it on each control-plane node at `/etc/kubernetes/static-pod-resources/kube-apiserver-pod-<revision>/secrets/encryption-config/encryption-config`. |
  | openshift-apiserver | routes | deployment | through kube-apiserver aggregation | etcd, directly (`etcd-client` secret) | The `openshift-apiserver/encryption-config` secret. Kubelet mounts it as a usual secret volume. |
  | oauth-apiserver | oauthaccesstokens, oauthauthorizetokens | deployment | through kube-apiserver aggregation | etcd, directly (`etcd-client` secret) | The `openshift-oauth-apiserver/encryption-config` secret. Kubelet mounts it as a usual secret volume. |

  Only kube-apiserver has a config on disk outside of etcd. The other two components are
  usual workloads. Their config is a secret in etcd, and kube-apiserver encrypts it like
  all other secrets. Clients send requests to these two components only through
  kube-apiserver aggregation. But these components read and write etcd directly, not
  through kube-apiserver. They send authentication and authorization (TokenReview,
  SubjectAccessReview) to kube-apiserver.

These library-go rules are important for a restore:

1. **The set of read keys decreases over time.**
   `state.KeysWithPotentiallyPersistedDataAndNextReadKey` keeps the newest key that has
   *all* resources migrated, the keys that are newer, and one older key. All other keys
   leave the config. After the second rotation with a completed migration, the oldest key
   is not in the config.
2. **The next key ID is the highest known key ID plus 1.** `planNextEncryptionKey` only
   uses the key secrets in the cluster.
3. **Rotation uses time.** The key controller makes a new key when the
   `migrated-timestamp` of the write key is older than the rotation interval. The default
   interval is one week.
4. **The prune controller** deletes the key secrets that are not in the set of read keys.
   It keeps the 10 newest unused key secrets.
5. **The deployer** reads the revision label of the running kube-apiserver pods. Then it
   gets the secret `encryption-config-<revision>`. If this secret does not exist, the
   deployer reports "converged, no encryption" (`deployer/revisionedpod.go`).

### What `cluster-restore.sh` does at this time

The script only replaces the etcd static pod and the etcd data directory on the restore
node. `disable-etcd.sh` stops etcd on the other control-plane nodes. kube-apiserver
continues to run on all nodes with the files that it had on disk before the restore.

This document uses these terms:

| Term | Meaning | Location |
|------|---------|----------|
| **restore node** | The control-plane node where `cluster-restore.sh` runs. | |
| **running revision** | The kube-apiserver static pod revision on the nodes when the restore starts. | `/etc/kubernetes/manifests/kube-apiserver-pod.yaml` |
| **running config** | The encryption config of the running revision. | `/etc/kubernetes/static-pod-resources/kube-apiserver-pod-<running-revision>/secrets/encryption-config/encryption-config` |
| **backup revision** | The kube-apiserver revision at the time of the backup. The restored etcd agrees with this revision. | The backup tarball |
| **backup config** | The encryption config of the backup revision. | `encryption_config_*.tar.gz`. In backups from before this change: `static_kuberesources_*.tar.gz`. |

`encryption-config` is a revision secret of kube-apiserver (`RevisionSecrets` in
cluster-kube-apiserver-operator). Thus, the installer writes it into
`kube-apiserver-pod-<revision>/secrets/encryption-config/encryption-config`.
`cluster-backup.sh` puts all of this revision directory into
`static_kuberesources_*.tar.gz`. Thus, each backup already contains the backup config.

For aescbc and aesgcm, this means that raw keys are in the backup directory, adjacent to
`snapshot_*.db`. For KMS, the config only refers to the plugin.
[Changes to the backup](#changes-to-the-backup) moves the config into a separate tarball.

## Problem

Example:

1. At the time of the backup, the cluster knows key 1.
2. The key controller makes key 2, and the migration to key 2 completes.
3. You restore the backup. The backup knows key 1, but not key 2.

The result:

* etcd has the key secret for key 1 only. The data in etcd uses key 1.
* The kube-apiserver config on disk is [2 (write), 1 (read)].

### Failure 1: the restored data becomes unreadable

After one rotation, the running config has key 1, and read operations are possible. After
a second rotation, the running config is [3, 2]. Then kube-apiserver cannot read data
that uses key 1.

All operators that need a secret fail. This includes the kube-apiserver operator and the
installer pods. These are the components that must install a correct config. **The
cluster cannot repair itself through the API.**

### Failure 2: a key ID with different key material

The cluster knows only key 1. The `migrated-timestamp` of key 1 has the same age as the
backup. Thus, the key controller immediately makes key **2** with *new* key material.

The running kube-apiserver already has a provider with the name `2`, with the *old* key
material. Between the restore and the next rollout, kube-apiserver writes data with the
old key 2. After the new config arrives, this data is unreadable. Also, the state
controller removes the old key 2, because it uses only the key secrets in the cluster.

Without a new key, the same problem occurs with key 1 as the write key. The next revision
does not know key 2 (OCPBUGS-142084).

With a new key 2, the control plane divides into two parts. A node with the new revision
has the new key 2. The other nodes keep the old key 2 on disk. Each side cannot read the
data that the other side writes (OCPBUGS-104617). Then kube-apiserver writes
`cipher: message authentication failed` or
`no matching key was found for the provided AES transformer` to its log.

### Failure 3: the encryption controllers use an incorrect start state, or stop

The deployer reads the revision labels of the running kube-apiserver pods:

* **All pods use the running revision:** `encryption-config-<running-revision>` is not in
  the restored etcd. The deployer reports "converged, no encryption". Thus, the state
  machine starts from an incorrect state.
* **The pods use different revisions:** For example, one node got a new revision and is
  in a crash loop. The deployer reports "not converged". All encryption controllers wait
  with `APIServerRevisionNotConverged`. The node must become ready for convergence, but it
  cannot decrypt the data. The cluster does not recover automatically (OCPBUGS-104617).

### Failure 4: the revision pruner deletes the running revision

After the restore, the `currentRevision` status of the operator is the revision from the
backup. This status does not change while the rollout fails. The static pod revision
pruner keeps `currentRevision`, but it does not keep the revisions that the nodes use.

In OCPBUGS-104617, the pruner deleted the running revision directories on the healthy
nodes. kube-apiserver on these nodes continued to run from memory. The sidecar containers
failed, because files were missing.

### openshift-apiserver and oauth-apiserver

The data of these components has two layers of encryption. The layers come from
different locations:

| Layer | Encrypted by | Key in the snapshot | Key that decrypts it after the restore |
|-------|--------------|---------------------|----------------------------------------|
| Their objects (routes, OAuth tokens) | openshift-apiserver / oauth-apiserver | The openshift-apiserver / oauth-apiserver key from the time of the backup | The config that their pods use |
| Their encryption config and key secrets | kube-apiserver (they are secrets) | The kube-apiserver key from the time of the backup | The **running** config of kube-apiserver |

In the snapshot, the two layers agree. But the kube-apiserver that runs *after* the
restore reads the outer layer. This kube-apiserver can have keys that are much newer.
Thus, failure 1 also occurs for these components:

* If the running config does not have the key from the time of the backup,
  kube-apiserver cannot decrypt their config secrets.
* Kubelet cannot update their secret volumes. New or restarted pods cannot mount their
  config.
* The old pods continue to run with the newer config in memory. They write routes and
  OAuth tokens with a key that the restored cluster does not know. This is failure 2
  again.

## Goals

* After a restore, all data that was readable before the restore is readable.
* The procedure finds problems *before* it moves the current data directory.
* The procedure operates without a reachable API. This is the usual condition for a
  disaster recovery.
* The procedure does not change state manually. library-go has a consistent state and
  continues its usual cycle: rotation, migration and pruning.

## Non-goals

* KMS mode. An offline examination of remote keys is not possible. The preflight shows a
  warning and you must use an explicit override.
* A restore across OpenShift upgrades. This is already not supported.
* Two-node clusters with fencing (TNF). These clusters have different guarantees and a
  different restore path (`cluster-restore-tnf.sh`, `disable-etcd-tnf.sh`). They need a
  separate design.

## Proposal

### Full roll back to the backup-time keys

The backup config can read all data in the restored etcd. There are two reasons:

* The backup was made while kube-apiserver did not progress. `cluster-backup.sh` makes
  sure of this.
* Each key is readable on all nodes before an API server writes with it.

The keys from after the backup are only necessary for data from after the backup. The
restore discards this data.

Thus, **if no API server with a key from after the backup writes to the restored etcd**,
these keys are not necessary. The rollback makes sure of this with fencing:

1. Stop kube-apiserver on all control-plane nodes before the restored etcd serves data.
2. Start one kube-apiserver on the restore node with the backup config.
3. Let the operator roll out a new revision to all nodes. The operator makes this revision
   from the key secrets in the restored etcd. These are the keys from the time of the
   backup.

After this, the key controller usually makes the next key ID with new key material. This
is the "key 2b" case from OCPBUGS-142084. Now, this is safe. No data uses the old key 2,
because no API server could write with it. This is a usual rotation.

**Do not add keys from after the backup to the config of the one kube-apiserver. This
also applies to read keys.** This kube-apiserver would have provider `2` with the old key
material. The operator then makes a new key 2 and rolls it out to the other nodes. The one
kube-apiserver cannot read the data that these nodes write with key `2`. This is the same
division as in OCPBUGS-104617.

How the rollback prevents each failure:

| Failure | Prevented by |
|---------|--------------|
| 1: restored data unreadable | The one kube-apiserver uses the backup config. This config reads all data in the snapshot. |
| 2: key IDs with different key material | Fencing. No API server writes with a key from after the backup. Thus, no data uses the old material of a reused ID. |
| 3: incorrect start state for the controllers | Phase 4 makes `encryption-config-<running-revision>` again, with the config of the one kube-apiserver. |
| 4: pruner deletes the running revision | The one kube-apiserver runs from a copy that the pruner does not manage. Also, the pruner does not delete revisions above `latestAvailableRevision` (refer to [Revision numbers after the restore](#revision-numbers-after-the-restore)). |
| openshift-apiserver, oauth-apiserver | kube-apiserver can decrypt their config secrets again. A restart of oauth-apiserver discards the queued write operations. Their old pods do not receive requests (refer to [openshift-apiserver and oauth-apiserver after the restore](#openshift-apiserver-and-oauth-apiserver-after-the-restore)). |

### Phases

The work is a set of subcommands under `cluster-etcd-operator restore-encryption`. The
logic is too complex for bash (bbolt read operations, AES, YAML). The restore scripts only
start the subcommands. The operator image is already on each control-plane node. The etcd
static pod uses it for the `etcd-readyz` and `etcd-rev` containers.

| Phase | Function | Location | Command | Destructive |
|-------|----------|----------|---------|-------------|
| 1 | Find the backup config | restore node | `restore-encryption backup-config` | no |
| 2 | Preflight: make sure that the backup config can read the snapshot | restore node | `restore-encryption preflight` | no |
| 3 | Fence and restore: stop etcd and the API servers, restore etcd | all control-plane nodes | `disable-etcd-and-apiservers.sh` (at this time `disable-etcd.sh`), `cluster-restore.sh` | yes |
| 4 | API restoration: one kube-apiserver with the backup config, then a redeployment | restore node | `restore-encryption start-apiserver` | yes |

Phases 1 and 2 must complete before a change occurs. If phase 2 fails, the cluster does
not change.

### Phase 1: locate the backup config (`backup-config`)

The rollback needs only one item of key material: the backup config. Each backup already
contains it. Thus, the procedure does not collect keys from the running cluster.

Phase 1 finds the backup config in the backup directory. It writes the config as an
`EncryptionConfiguration` for phases 2 and 4. The file has mode `0600`, and the write
operation is atomic.

| Source | Backups |
|--------|---------|
| `encryption_config_*.tar.gz` | Made after [the backup change](#changes-to-the-backup) |
| `static_kuberesources_*.tar.gz` | Made before the change. The file is at the same path in the tarball. |

Phase 1 also records the backup revision. It gets the revision from the name of the
revision directory in the tarball.

Not all backups have an encryption config. Also, a cluster with encryption now possibly
did not have encryption at the time of the backup. Phase 1 examines three conditions:

* Does the snapshot contain encrypted values?
* Is there a backup config?
* Does the running revision on the restore node have an encryption config?

This gives four cases:

| Snapshot encrypted | Backup config found | Running config exists | Case | What phases 2 and 4 do |
|---|---|---|---|---|
| any | yes | any | Encryption was on at the time of the backup (possibly with an `identity` write key). | The rollback, as this document describes. |
| yes | no | any | The admin keeps the encryption tarball at a different location. | Phase 1 fails. The message gives the name `encryption_config_<datetime>.tar.gz` and tells the admin to copy the file adjacent to the snapshot. |
| no | no | yes | Encryption was enabled after the backup. | The rollback with an `identity`-only config. Refer to the paragraph below. |
| no | no | no | Encryption was never enabled. | No encryption config. Phase 4 starts kube-apiserver with no change and does not do the deployer step. |

**Encryption enabled after the backup:** All restored data is plaintext. But after the
migration, the running config possibly does not have `identity` for read operations.
Also, it has keys from after the backup. This is the same problem as with an encrypted
backup, and the solution is the same:

* Phase 1 writes an `EncryptionConfiguration` with only the `identity` provider for the
  encrypted resources.
* Phase 4 uses this config in the same way as a backup config.

You cannot remove the file. When encryption is on, the config observer of the operator
sets `encryption-provider-config` in the kube-apiserver config. The observer does not
remove this setting
(`library-go/pkg/operator/encryption/observer/observe_encryption_config.go`). Thus, the
running revision must have the file.

In this case, phase 4 does not do the deployer step. The backup revision had no
encryption config. Thus, the "converged, no encryption" result of the deployer for the
missing `encryption-config-<running-revision>` is correct. The restored `APIServer`
resource shows that encryption is off. Thus, the new revision also has no encryption
config. After the restore, the admin must enable encryption again.

### Phase 2: preflight (`preflight`)

This phase runs on the restore node before all destructive steps.

1. **kube-apiserver coverage:**
   * Read the snapshot offline (bbolt, read-only), under the prefixes that kube-apiserver
     encrypts (`/kubernetes.io/secrets/`, `/kubernetes.io/configmaps/`).
   * Collect the provider prefixes, for example `k8s:enc:aescbc:v1:<id>:`.
   * Each ID must be in the backup config.
   * If a value has no prefix, `identity` must be in the backup config.
2. **Decryption test:** Decrypt one value for each key ID. This shows that the key
   material is correct.
3. **openshift-apiserver and oauth-apiserver:**
   * Decrypt their `encryption-config` secrets from the snapshot with the backup config.
   * Do the same coverage check and decryption test for routes and OAuth tokens, with
     these configs.
4. **Running revision present:** The restore node must have
   `kube-apiserver-pod-<running-revision>/` and its manifest. Phase 4 uses this directory.
5. **Report:** Show a report. If an item is missing, stop with a non-zero exit code. For
   KMS mode, show a warning and require `--skip-kms-check`.

### Phase 3: fence and restore

1. **Fence kube-apiserver:**
   * On each control-plane node that is not the restore node, the disable script stops
     etcd, as at this time.
   * The script also moves the kube-apiserver manifest into the directory for stopped
     manifests, adjacent to the etcd manifest. Then it waits until the containers stop.
   * `cluster-restore.sh` does the same steps on the restore node.
   * From this step until phase 4, the API is not available. This is also true for the
     current restore procedure.

   Most of the time in this step is the graceful termination of kube-apiserver (160
   seconds). In the validation run, the fencing took 2m45s of an API outage of 6m40s. At
   this point, kube-apiserver must not serve requests. Thus, the scripts can stop the
   containers with a short `crictl stop --timeout`.
2. **Restart oauth-apiserver:**
   * After no kube-apiserver runs on a node, the disable script stops the oauth-apiserver
     containers on its node with `crictl stop`.
   * `cluster-restore.sh` does the same on the restore node.
   * Kubelet starts the containers again immediately. This is the objective: a new process
     is sufficient. Refer to
     [openshift-apiserver and oauth-apiserver after the restore](#openshift-apiserver-and-oauth-apiserver-after-the-restore).
   * openshift-apiserver does not need this step.
3. **Move the revisions from after the backup:**
   * On each node, move the kube-apiserver revision directories above the backup revision.
     Move them from `/etc/kubernetes/static-pod-resources/` to
     `/home/core/assets/static-pod-resources-stopped/`.
   * On the restore node, first copy the running revision to
     `/etc/kubernetes/static-pod-resources/restore-kube-apiserver-pod/`. Phase 4 uses this
     copy.
   * Refer to [Revision numbers after the restore](#revision-numbers-after-the-restore) for
     the reason.
4. **Restore:** Do the usual etcd snapshot restore, with no change.

**New name for `disable-etcd.sh`:** The script does more than to disable etcd. Thus, it
must have a new name, for example `disable-etcd-and-apiservers.sh`. The script does these
steps:

* It stops etcd and kube-apiserver.
* It restarts oauth-apiserver.
* It moves the revisions from after the backup.

The `etcd-scripts` ConfigMap (`bindata/etcd/scripts-cm.yaml`) delivers the script. The
restore documentation of each release tells admins to use `disable-etcd.sh`. Thus, keep
`disable-etcd.sh` as a small wrapper that starts the new script. Keep it until the
documentation of all supported releases uses the new name.

The procedure does the fencing on all clusters, with or without encryption. Without
encryption, the fencing is not necessary. The restore increases the etcd revision and
marks it as compacted. Thus, each kube-apiserver discards its watch cache and lists all
objects again. But the fencing does not cause problems. One procedure for all clusters
makes the documentation and the scripts easier.

**Do not put back** the kube-apiserver manifests and revision directories that phase 3
moved. They are from the running revision, with the keys from after the backup. The nodes
get kube-apiserver again only through the installer, with a revision from the restored
cluster. The moved directories contain raw keys from after the backup. Delete them after
the redeployment completes.

### Phase 4: API restoration (`start-apiserver`)

On the restore node, after etcd runs from the snapshot:

1. **Replace the encryption config in the copy:**
   `restore-kube-apiserver-pod/secrets/encryption-config/encryption-config` becomes the
   backup config from phase 1, or the `identity`-only config (refer to phase 1).
2. **Start kube-apiserver from the copy:**
   * Write the pod manifest of the running revision to
     `/etc/kubernetes/manifests/kube-apiserver-pod.yaml`.
   * Change only the resource-dir hostPath, from `kube-apiserver-pod-<running-revision>`
     to `restore-kube-apiserver-pod`. Do not change the revision label or other values.

   kube-apiserver uses host networking (ports 6443, 6080 and 17697). Thus, there must never
   be two kube-apiservers on one node. The procedure prevents this:

   * Phase 3 moved the original manifest and waited until its containers stopped.
   * The copy has the same file name and pod name. Thus, kubelet sees the same static pod.
   * Later, the installer writes a new revision to the same manifest path. Kubelet
     operates as for all revision changes. It does not start a static pod until the
     previous pod with the same name stops (`allowStaticPodStart` in
     `pkg/kubelet/pod_workers.go`).
   * The `setup` init container of the pod also waits until the old kube-apiserver
     releases its lock file.

   Never start the copy with a different file name or pod name.

   kube-apiserver uses the running revision for all items except the encryption config.
   Refer to [Certificates](#certificates) for the limits of this.
3. **Deployer step (failure 3):** After the API is available, make the secret
   `openshift-kube-apiserver/encryption-config-<running-revision>` with the backup config.
   * The mirror pod has the label of the running revision. Thus, the deployer uses this
     name.
   * If the secret exists, the running revision is the backup revision, and the content is
     the same. No step is necessary.
   * In the `identity`-only case, do not do this step.
   * The restored etcd already contains the backup config as
     `encryption-config-<backup-revision>`. Copy this secret to the new name.
4. **Force a redeployment** of etcd, kube-apiserver, kube-controller-manager and
   kube-scheduler. The current restore procedure also does this. The kube-apiserver
   operator makes the new revision from the key secrets in the restored etcd. These are the
   keys from the time of the backup. Then the operator rolls out the revision to all nodes.

   Two conditions cause a delay. Both conditions also apply to the current restore:

   * The etcd operator does not make a new revision while only one member is healthy
     (`RevisionControllerDegraded: CheckSafeToScaleCluster found 1 healthy member(s) out
     of the 3 required by the HAScalingStrategy`). Set
     `useUnsupportedUnsafeNonHANonProductionUnstableEtcd` during the restore. The disaster
     recovery tests in openshift/origin (`test/extended/dr`) also do this. Remove the
     setting after etcd has all members again.
   * The kube-apiserver operator does not make a new configuration while etcd has fewer
     than two live endpoints
     (`apiServerArguments.etcd-servers has less than two live etcd endpoints`).

   Thus, the one kube-apiserver runs from the copy until etcd has all members again. In the
   validation run, this took approximately 29 minutes. The copy must stay in its location
   for this time. Then the installer updated the fenced nodes first, one node at a time.
   The restore node was the last node.
5. **The rotation continues as usual.** With an old backup, the key controller makes the
   next key. The state controller rolls it out first as a read key, then as the write key.
   Then the storage migration writes all data again.
6. **Clean up** after all nodes use a new revision. Delete `restore-kube-apiserver-pod/`
   and `/home/core/assets/static-pod-resources-stopped/`.

### Revision numbers after the restore

These results come from the static pod controllers of library-go
(`pkg/operator/staticpod/...`), and from cluster-kube-apiserver-operator.

**The next revision has the same number as a directory on disk.** The revision controller
uses only the revision configmaps in the API. After the restore, it makes revision
`latestAvailableRevision + 1`, which is the backup revision plus 1. The revision on the
nodes has no effect on this number.

The installer does not refuse a `kube-apiserver-pod-<N>` directory that exists. It
replaces each configmap and secret subdirectory and writes the pod manifest again. All
other files stay in the directory. Without step 3 of phase 3, these problems occur:

* Old optional resources from the newer revision stay in the new revision. This includes
  `secrets/encryption-config/` with keys from after the backup, if the new revision has no
  encryption config.
* The installer writes into `kube-apiserver-pod-<running-revision>` when it installs a
  revision with that number. After a restore, approximately five new revisions come
  quickly (redeployment, certificate regeneration, key rotation). Thus, this can occur
  while the kube-apiserver on the restore node still runs from that directory.

The procedure prevents these problems. It moves the revisions from after the backup, and
it starts kube-apiserver from a copy.

**The name of the copy is important.** The pruner sees each directory that starts with
`kube-apiserver-pod` as a revision. It reads the remaining part of the name as a number.
With a directory name such as `kube-apiserver-pod-restore`, each prune run on that node
fails. Thus, the name of the copy does not start with this prefix.

**The pruner cannot delete the copy that phase 4 uses.** The prune pod receives
`--max-eligible-revision=<latestAvailableRevision>`. It does not delete a directory above
this number. It also ignores directories without its prefix. Failure 4 in OCPBUGS-104617
occurred because the revisions of the operator went above the running revisions while the
rollout did not progress. In the rollback, the one kube-apiserver does not run from a
revision directory.

**The fenced nodes get kube-apiserver again through the installer:**

* The installer accepts a missing manifest. It does not wait for the old pod. It only
  waits for other installer pods on the node.
* The installer controller selects nodes without a mirror pod first. Then it selects the
  restore node. On the restore node, the mirror pod label (running revision) is different
  from `currentRevision` (backup revision).
* The installer updates one node at a time. A node is complete only when its new mirror
  pod is Ready at the target revision.
* There is no timeout. If the new kube-apiserver on a fenced node does not become Ready,
  the rollout stops. The admin must examine that node. This is the same as for a rollout
  that stops at this time.
* The startup monitor is not used. It runs only on single-node clusters.

### openshift-apiserver and oauth-apiserver after the restore

In the validation run, the two operators rolled out new pods soon after the restore. The
Endpoints pointed only to these new pods.

Usually, kubelet replaces their running pods with the restored pods after the one
kube-apiserver can decrypt their config secrets. The running pods are not in the restored
etcd if each change to the encryption config rolls out new pods. The validation examines
this. The restored pods mount the config from the time of the backup. This config agrees
with their restored data. The keys from after the backup are discarded, as for
kube-apiserver.

But the fencing of kube-apiserver does not fence these components. They connect to etcd
directly. Their old pods have keys from after the backup in memory. These pods can connect
to the restored etcd immediately when it serves data. Two conditions control if they write
to etcd. The code of openshift-apiserver, oauth-apiserver and openshift-kubernetes gives
the answers:

1. **Write operations without a request:**
   * openshift-apiserver does not write to its storage without a request. Route host
     allocation occurs during create and update requests. Route status comes through the
     `/status` endpoint. Its post-start hooks only start caches. Or they write cluster
     roles and a service account through kube-apiserver, one time at startup.
   * oauth-apiserver **does** write without a request:
     * Its token timeout updater (post-start hook
       `openshift.io-StartTokenTimeoutUpdater`, `pkg/tokenvalidation/timeoutvalidator.go`)
       puts tokens in a queue in memory during a token review.
     * Later, it does a Get and an Update of `OAuthAccessToken` through its loopback
       client. This can occur a long time after the request, after kube-apiserver stopped.
     * It writes with the key from after the backup if the Get is successful. The Get is
       successful while its config can read the key from the time of the backup.
     * After the rollback, nobody can decrypt such a token. This stops the list operation
       for `oauthaccesstokens` and the storage migration of the next rotation.
   * Token expiry uses an etcd lease from the time of creation. No controller does this.
     Thus, token expiry does not write.

   The queue is only in memory. Only token reviews add items to it, and a token review
   needs a request. Thus, phase 3 restarts the oauth-apiserver containers after all
   kube-apiservers stopped. The new process starts with an empty queue. Nothing can add
   items to the queue until phase 4.
2. **Requests to the old pods:**
   * Clients send requests to these servers only through kube-apiserver aggregation.
   * These servers send token authentication and authorization to kube-apiserver.
   * Thus, while all kube-apiservers are stopped, no usual request goes through.
   * After phase 4, kube-apiserver sends aggregated requests to endpoints
     (`enable-aggregator-routing: "true"` in the default config of the operator). It reads
     the v1 Endpoints from its storage, which is the restored etcd.
   * These Endpoints point to the pod IPs from the time of the backup, not to the old
     pods. This is true until kubelet replaces the pods.
   * There are two exceptions. A client can send a `system:masters` client certificate
     directly to a pod IP. Or a new pod can get the IP of an old pod. These conditions do
     not occur in a usual restore.

### Certificates

The fencing and the one kube-apiserver do not change certificates. But a restore returns
the certificate secrets and CA bundles in etcd to their earlier state. This is the same
as for the encryption keys. kube-apiserver gets its certificates from two locations, and
the two locations operate differently:

| Location | Examples | After the restore |
|----------|----------|-------------------|
| Revision resources in `kube-apiserver-pod-<revision>/` | The encryption config, kubeconfigs, `config.yaml` | Phase 4 uses a copy of the running revision. Thus, these resources stay current. |
| `kube-apiserver-certs/`. The `kube-apiserver-cert-syncer` container updates it. | `client-ca`, `aggregator-client-ca`, the serving certificates, `kubelet-client` (`CertConfigMaps` and `CertSecrets` in cluster-kube-apiserver-operator) | The cert syncer copies the content of etcd. Thus, these items return to the versions from the time of the backup. |

Thus, the running revision does **not** keep the CA bundles current. A CA can change
between the backup and the restore. Then the restored `client-ca` does not trust client
certificates with a signature from the new CA. This is the node authentication failure
from OCPBUGS-142084. The same failure can occur with the rollback.

Expired certificates are possible on two sides:

* **The certificates of the backup can be expired** at the time of the restore. The cert
  syncer copies them. Then kube-apiserver serves or trusts expired certificates. This
  continues until the operators and the `kube-apiserver-cert-regeneration-controller`
  container make new certificates.
* **The certificates of the running revision can be expired** if the cluster was not
  available for a long time before the restore. Then phase 4 starts kube-apiserver with
  expired certificates. This is the current scenario for a recovery from expired
  certificates.

These problems are not specific to encryption. The current restore has the same risk. The
rollback must not make the risk larger:

* Keep the fencing time as short as possible.
* The preflight must show a warning for expired certificates, or for certificates that
  expire soon. This applies to certificates on disk and in the snapshot.

A solution for the certificate problem itself is a separate design. For example, the
procedure could keep the current CA bundles across a restore.

### Changes to the backup

Only the config of kube-apiserver is outside of etcd. Thus, only kube-apiserver needs a
change. The configs and keys of openshift-apiserver and oauth-apiserver are already
secrets in the snapshot. kube-apiserver encrypts these secrets. Thus, the backup config of
kube-apiserver is the root key for all data.

If the backed-up kube-apiserver revision has an encryption config, the backup writes this
config into a separate tarball:

```
snapshot_<datetime>.db
static_kuberesources_<datetime>.tar.gz    # without secrets/encryption-config/
encryption_config_<datetime>.tar.gz       # only secrets/encryption-config/, mode 0600
```

* **The paths in the tarballs are the same.** The encryption tarball keeps the path
  `static-pod-resources/kube-apiserver-pod-<revision>/secrets/encryption-config/encryption-config`.
  Extract the two tarballs into `/etc/kubernetes`. The result is the same as with one
  tarball at this time. The resources tarball does not have this path.
* **The name must not start with `static_kuberesources`.** The two restore paths find the
  resources tarball with this prefix:
  * `cluster-restore.sh` uses `ls -vd static_kuberesources*.tar.gz | tail -1`.
  * `findTheLatestRevision` in `pkg/cmd/backuprestore` uses the newest mtime.

  These lookups can select a file with the name `static_kuberesources_encryption_*`
  instead of the correct file.
* **Only if there is a config.** Clusters without encryption get the same two files as at
  this time. With KMS, the config has no raw keys. But the backup also writes it to a
  separate tarball. Thus, there is only one layout.
* **The admin can keep the encryption tarball at a different location.** The snapshot and
  the resources tarball can go to one location. The encryption tarball can go to a
  different location with more access control. For a restore, copy it adjacent to the
  snapshot again. If you do not do this, phase 1 fails.

All components that write, read or prune backups must know the new file:

| Location | Change |
|----------|--------|
| `bindata/etcd/cluster-backup.sh` | Write the second tarball. Remove the path from the first tarball. |
| `pkg/cmd/backuprestore` (`backuputils.go`, for `EtcdBackup` and periodic backups) | The same split. The termination log shows the new file with the current asset type `StaticKubeResources`. Refer to the paragraph below. |
| `pkg/backuphelpers` (`backupFilePattern`) | Accept `encryption_config_<datetime>.tar.gz`. If not, `prune-backups` refuses the file in `deleteByName`, and `ListBackupFiles` does not show it. Then old keys stay on disk for all time. |
| `bindata/etcd/cluster-restore.sh`, `pkg/cmd/backuprestore/restoreutils.go` | Extract the encryption tarball if it exists. The etcd restore does not need it. Thus, it stays optional. |
| `restore-encryption backup-config` | Read the backup config from the encryption tarball. For older backups, use the resources tarball. |
| `test/e2e/backup.go` | Expect the third file on clusters with encryption. |

**Asset type:** `EtcdBackupAssetType` in openshift/api has two functions in an
`EtcdBackup`:

* `spec.assets` tells which items to back up (enum `Snapshot;StaticKubeResources`).
* `status.files[].assetType` records the items that the backup wrote.

The encryption tarball keeps the type `StaticKubeResources`. It is part of the static pod
resources, and the split is only for storage. Thus, a request for `StaticKubeResources`
writes the two tarballs. The status shows the two files with that type. A new type needs a
change to the API. It also needs a decision about the meaning of a request for only this
type. The name of each file is sufficient to tell the files apart.

## Validation

We did the procedure manually on a three-node OpenShift 5.1 nightly cluster. The
control-plane nodes were also workers. Shell scripts did the work of the subcommands.

The setup:

1. Enable aescbc encryption. Wait until the three components report `EncryptionCompleted`
   with key 1.
2. Make a backup with `cluster-backup.sh` on the restore node, at kube-apiserver revision
   8. The backup config in the tarball has only key 1.
3. After the backup, make a namespace, a secret, a configmap and a route.
4. Force two key rotations for the three components:
   * Use `unsupportedConfigOverrides` `encryption.reason` for kube-apiserver and
     openshift-apiserver.
   * Use `oauthAPIServer.encryption.reason` for authentication.

   After this step, each running config is `[3, 2, identity]` at revision 13. Key 1 is not
   on a node. Thus, a restore without the rollback causes failures 1 and 2.

Then we did phases 3 and 4, as this document describes:

* A privileged pod on the restore node did the node steps. It connected to the other
  control-plane nodes with ssh. The key setup was the same as in the disaster recovery
  tests in openshift/origin.
* We made the pod after the backup. Thus, kubelet deletes the pod immediately when
  kube-apiserver serves the restored data.
* For this reason, the pod started all node steps as a host process.
* The steps that need the API ran from outside of the cluster.

Results:

| Check | Result |
|-------|--------|
| The one kube-apiserver can read the restored data | Yes. A list of all secrets, configmaps and routes showed no errors. The objects from after the backup were not there, as expected. |
| Values with a key from after the backup | None. After the restore and the full redeployment, each secret, configmap, route and OAuth access token value in etcd starts with `k8s:enc:aescbc:v1:1:`. This includes an OAuth access token that we made after the restore. |
| Key IDs with different key material | None. Each component kept only key 1. The desired configs were `[1, identity]`. The backup was less than one day old, thus no rotation was necessary. With an older backup, the key controller makes the next key immediately. After the rollback, this is safe. |
| Mirror pods of the fenced nodes | Kubelet removed the mirror pods that came from the restored etcd. Until the redeployment, only the mirror pod of the restore node existed. It had the label of the running revision. |
| The fenced nodes get kube-apiserver again | The installer updated the two fenced nodes first, one node at a time. Refer to [Revision numbers after the restore](#revision-numbers-after-the-restore). |
| The restore node changes from the copy to a new revision | No problems. The `setup` container got the lock immediately (`flock: getting lock took 0.000006 seconds`). `lock.log` had no entries. The new revision runs from a new `kube-apiserver-pod-<revision>` directory. |
| openshift-apiserver and oauth-apiserver | The two components rolled out new pods after the restore. The Endpoints pointed only to the new pods. |
| API outage | 6m40s. Of this time, 2m45s was the wait for the graceful termination of kube-apiserver during the fencing. |

This run did not examine these items:

* The restart of oauth-apiserver in phase 3. There were no OAuth tokens before the
  restore, thus the queue was empty. A test needs tokens with an inactivity timeout that
  clients use immediately before the fencing.
* The rotation after the restore. No rotation was necessary.
* The certificate items in [Certificates](#certificates). No certificate changed or
  expired between the backup and the restore.
* The `identity`-only case (encryption enabled after the backup).

## Alternatives

### Roll forward: teach the restored cluster the post-backup keys

This was the first version of this design. All kube-apiservers continue to run. The
restored cluster gets the keys from after the backup:

1. Before the restore, collect all current keys (from the API, the node disk and the etcd
   data directory).
2. On **each** control-plane node, merge the running config with the backup config. The
   newest key stays the write key. All keys are readable.
3. After the API is available, make the missing key secrets in `openshift-config-managed`
   again. Remove the migration annotations. Thus, library-go sees the newest key as not
   migrated. It does a storage migration to this key. Then it removes the older keys.

| | Roll forward | Rollback (proposal) |
|---|---|---|
| Keys from after the backup | The cluster gets these keys | Discarded |
| Necessary work | Collect all keys of all components, merge the config on each node, reconcile before the key controller operates | Fence all kube-apiservers before the restored etcd serves data |
| Race with the key controller | Yes. If the key controller makes a new key before the reconcile, IDs are the same. | None |
| Where the config changes | Each control-plane node | Only the restore node |
| openshift-apiserver, oauth-apiserver | Collect their keys from after the backup from kubelet secret volumes or from the etcd data directory, and reconcile these keys too | Discarded |

The race was the reason for the decision. Step 3 must occur before the key controller
makes the next key. With an old backup, the key controller does this at its first sync.

### Restore the control plane static pods from the backup

Stop kube-apiserver, kube-controller-manager and kube-scheduler on each node. Start the
versions from the backup tarball. Then the encryption config agrees with the restored
etcd. The revision numbers agree with the operator status. `cluster-restore.sh` still
contains a function `restore_static_pods` that it does not use. This function is from the
time when the restore operated in this way.

This was the workaround in OCPBUGS-142084. It failed when a certificate changed between
the backup and the restore. The kube-apiserver from the backup did not trust the new node
client CA. But kube-controller-manager continued to sign with the new CA. The rollback
uses the useful part of this alternative: the encryption config from the time of the
backup. It keeps all other items from the running revision.

### Have the kube-apiserver operator import keys from disk

The kube-apiserver operator (in library-go) reads the encryption config of the running
revision from the nodes. It adds unknown keys as read keys. This is a roll forward that
the operator does. These are the problems:

* The operator cannot read files on the nodes directly. It needs a new path through the
  installer or a node agent.
* It only applies to kube-apiserver keys.
* It has the same race with the key controller.

### Disable and re-enable encryption after the restore

The recovery in OCPBUGS-104617 used this method. These are the problems:

* It operates only after all data is readable again. Thus, the same key recovery is
  necessary first.
* It writes all encrypted resources two times.
* It possibly does not complete. kube-apiserver continues to serve requests during the
  migration. A controller that writes a secret or configmap again and again can continue
  to make data with a key that the migration must remove.

In the rollback, kube-apiserver is stopped during the fencing. Thus, no component can
write.
