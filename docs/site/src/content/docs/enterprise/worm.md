---
title: Recording retention (WORM)
sidebar:
  badge:
    text: Enterprise
---

Werbot Enterprise locks session recordings in the recordings bucket with S3 Object Lock, so nobody can delete or change them before a date, and keeps them under legal holds for as long as a case needs them. It needs a [license](/enterprise/license/) with the feature `worm`.

Owners and admins manage it in **Settings → Recording retention** (`/settings/retention`): the **Rules** tab locks recordings, the **Legal holds** tab keeps them. Every change asks for your second factor again and is audited (`retention_rule.create`, `retention_rule.update`, `retention_rule.delete`, `legal_hold.create`, `legal_hold.release`). Werbot itself adds `recording.lock_delayed` and `recording.lock_given_up` ([Rules](#rules)), and `legal_hold.storage_unavailable`, `legal_hold.storage_available` and `legal_hold.given_up` ([below](#when-a-bucket-cannot-be-read)). The API is `werbot.ee.v1.RetentionService` and `werbot.ee.v1.LegalHoldService`.

## The bucket

Rules need recordings in an S3 bucket with Object Lock ([Session recordings](/configuration/#session-recordings)). The page shows the state of the bucket that new recordings of your organization go to at the top, in words: "Recordings are stored on the file system, which cannot lock them…" for the file system, "The recordings bucket cannot lock objects…" for a bucket without Object Lock, and "Object Lock is on in the recordings bucket." (with its default retention, if any) when rules can lock.

- Object Lock can only be turned on when the bucket is created, and it turns on versioning. An existing bucket without it cannot lock: create a new one.
- **AWS S3** works. **Hetzner Object Storage** works (tested in `nbg1`). **SeaweedFS** works from 3.94 (tested with 4.48).
- **Cloudflare R2** has no S3 Object Lock API: rules are refused there and Werbot sends no lock request.
- **MinIO** Community Edition is archived and not supported.
- Recordings on the file system cannot be locked.

When the bucket cannot lock or cannot be read, **Create rule** and **Save rule** are refused, and the error message names the reason:

| Message | What to do |
| --- | --- |
| `recordings storage does not support object lock` | Move recordings to an S3 bucket with Object Lock. |
| `object lock is not enabled on the recordings bucket` | Create a new bucket with Object Lock and point Werbot at it. |
| `Cloudflare R2 does not support the S3 Object Lock API; use AWS S3 or SeaweedFS 3.94 or later` | Use AWS S3 or SeaweedFS. |
| `the storage does not implement the S3 Object Lock API (SeaweedFS 3.94 or later is required)` | Upgrade SeaweedFS, or use AWS S3. |
| `the recordings bucket cannot be read now, so it is not known whether it can lock; check the bucket and its settings and try again` | Check that the bucket answers and that its access key has `s3:GetBucketObjectLockConfiguration`. |

When the bucket has a default retention, the banner shows its mode and days. A rule may not be weaker than it: a shorter rule, or a `governance` rule on a `compliance` bucket, is refused with `rule is weaker than the bucket default retention`. Werbot compares them only when you save the rule, so check your rules after you change the bucket or its default retention: a rule that is weaker then locks nothing. The metric `werbot_ee_worm_bucket_lock_ok` is 1 when the bucket of the installation could lock at the last check, which runs at the start of the server and after a change of the license. It says nothing about the own buckets of organizations.

The access key of the bucket, that of the installation or an own one, needs every right that Werbot needs [without rules](/scaling/#session-recordings) and two more: `s3:PutObjectRetention` for rules and `s3:PutObjectLegalHold` for legal holds. Give it only these. Without `s3:ListBucket` AWS S3 answers `AccessDenied` for an object that is missing. A legal hold job then takes the whole bucket for one that refuses and stops at that recording. Do not give it `s3:BypassGovernanceRetention`: Werbot never bypasses a retention.

Neither the state on this page nor the check of an own bucket tests `s3:PutObjectRetention` and `s3:PutObjectLegalHold`. When one of them is missing, the page still says that Object Lock is on, and rules can be saved. The audit log shows it after some minutes: `recording.lock_delayed` when a recording finished and could not be locked, `legal_hold.storage_unavailable` for a legal hold, both with the code `AccessDenied`.

The page does test `s3:GetObjectLegalHold`. Without it, or without `s3:ListBucket`, rules and legal holds work and the page shows a warning: Werbot then cannot see whether an object had a legal hold before, so the release of a hold [leaves it on the object](#legal-holds-that-stay). For the bucket of the installation the server writes the same warning to its log at the start and after a change of the license.

### The organization's own bucket

An organization can keep its recordings in [its own bucket](/organization-data/#own-recording-bucket). Its rules and legal holds then lock the objects in that bucket, also when the installation records to the file system. The bucket needs Object Lock, as above, and the access key of the bucket needs the permissions listed above. A recording is locked in the storage it lies in, so recordings made before the bucket was set are locked, if at all, in the storage of the installation.

A lock in your own bucket is set on your objects: in `compliance` mode you cannot delete them before the date either. Removing or changing the bucket does not lift any lock.

Each organization has its own answer to whether its recordings can be locked, and a bucket of one organization that refuses or cannot be read has no effect on the locks of another. But all organizations share the workers that lock. Each server has two for finished recordings and the daily retention, and two for legal holds. A job keeps its worker for up to 9 minutes while it waits for a slow bucket, or up to a minute for a legal hold. Two recordings in one slow bucket can therefore keep both workers of a server busy, and other organizations then get their locks later.

## Rules

A rule names which recordings it locks, for how long and in which mode:

- **Name**: 1 to 63 lower-case letters, digits and `-`, starting with a letter or digit (`^[a-z0-9][a-z0-9-]{0,62}$`).
- **Resources**: all resources, a list of resources, or labels (a recording matches when its resource has every label).
- **Retention, days**: 1 to 36,500.
- **Mode**: `governance` or `compliance`.
- **Priority**: 0 to 1000.

When a recording finishes, the first rule that matches it locks it: the highest priority first, then by name. Only one rule locks a recording. The rule sets the retention on every object of the recording, its chunks and its signed `manifest.json`, until the retention date: the lock time plus the rule's days. If the lock fails, because the bucket does not answer or refuses, the `recording.lock` job is retried with a growing delay, 25 attempts over about 20 days. At the fifth attempt, some minutes after the recording finished, the audit log gets `recording.lock_delayed`, and after the last one `recording.lock_given_up`. Both name the session and the code of the bucket, for example `AccessDenied` or `timeout`; `failed` stands for any other reason. If the server crashes during the last attempt, `recording.lock_given_up` is missing. After the last attempt the job is discarded: the server log shows `Job errored` (without `; retrying`) for `job_kind` `recording.lock`, and the recording stays unlocked and follows the organization's retention. While the own bucket of a recording is removed or replaced, no attempt is used up: the job tries again every hour until the bucket is back.

A rule changes only recordings that finish after it is saved. Changing or deleting a rule does not unlock or shorten what it already locked.

### Modes

- `governance`: S3 refuses to delete or shorten the lock, except for a principal with `s3:BypassGovernanceRetention`. Werbot never uses that right.
- `compliance`: nobody, including the bucket owner, can delete the recording or shorten its lock until the date. This cannot be undone. The form asks you to type the rule name again before it saves a `compliance` rule.

### When recordings are deleted

The rule's date replaces the organization's recording retention (**Settings → General → Session recordings**) for the recordings it locks. The daily `recording.retention` job deletes such a recording once its date has passed, even when the organization keeps recordings forever. Set the rule's days to how long the recordings must exist.

Werbot does not delete a recording before its `recording.lock` job is over. The recording can therefore stay about 20 days longer than its retention, or for as long as its own bucket is away.

A rule does not protect every recording. A recording that was never finished, because its gateway never came back, is deleted once the retention of the organization is due, without a rule being asked. So is a recording whose lock job failed until it was discarded (25 attempts, about 20 days). A legal hold keeps both.

Recordings without a rule follow the organization's retention as before. Recordings that finish while the organization does not have the `worm` feature, by its license or its [plan](/enterprise/#organizations-and-plans), are never locked by rules, also not later.

## Legal holds

A legal hold keeps recordings for a case until it is released, whatever their rule or the organization's retention says. A hold names:

- **Case**: 1 to 200 characters.
- **Users**, **resources** and **session IDs**: 1 to 1000 in all. They are not checked: a hold may name a deleted user, resource or session.
- **From** and **To**: a recording is held when it overlaps this window. It lasts from the start of its session to the end, or until it is finished when that is later: a gateway that lost its link sends the rest afterwards. A recording that is not finished has no end yet. **From** must be before **To**.

**Create** shows how many finished recordings the hold matched that are complete. The sessions of all that it matched stay in the hold, so the hold keeps them after their user or resource is deleted. A recording that finishes later and matches an active hold is added to it too.

A recording that `recording.retention` is deleting at that moment, or that lost parts in a deletion before, is not counted; what is left of it is kept ([Audit export](/audit-export/#retention)). When a deletion failed before you create the hold, for example because the bucket did not answer, the recording is not counted until the next daily run of `recording.retention`, even if nothing of it is missing. The hold keeps it all the same.

While the hold is active:

- `recording.retention` skips the recording and counts it in `werbot_recording_retention_skipped_total{reason="held"}`.
- On a bucket with Object Lock every object of the recording gets an S3 legal hold. A recording that finishes under the hold gets it from its `recording.lock` job, which has 25 attempts ([Rules](#rules)); if all of them fail, it gets none. A bucket without Object Lock, or the file system, has no S3 legal hold: the hold works only in the Werbot database.
- The daily `audit.retention` job keeps every month of audit and query events that overlaps the window or has an event of the organization from it, also one that was written later ([Audit export](/audit-export/#retention)). The monthly tables are shared by all organizations, so a hold of one organization keeps those months for all of them. It does not extend the retention of their plans.

**Release** ends the hold. A background job then turns off the S3 legal holds that Werbot set itself, on every recording that no other active hold covers; the others [stay](#legal-holds-that-stay). The job also runs while only the plan of the organization lacks `worm`; without the feature in the license it waits. An object that is gone from the bucket counts as free. An S3 legal hold has no end date: it stays on the object until that job removes it. A job works on 100 recordings and for a minute at most, then another one goes on from there, also inside a recording with thousands of objects. A hold has one such job at a time, so a hold on very many recordings can take hours. A released hold stays in the list.

### Legal holds that stay

S3 keeps one legal hold for an object version and does not say who set it. Before Werbot sets one, it reads whether the object has one already, and notes the answer. A release turns off only what Werbot set itself. It leaves:

| Reason | What it means |
| --- | --- |
| `before_hold` | The object had a legal hold before the first hold of Werbot covered it, or got one after the release. |
| `before_notes` | Who set the legal hold on recordings that were held before 1.3 is not known. |
| `unknown` | The bucket did not say whether the object had one, or the server stopped, or an answer got lost, while the legal hold was being changed. |
| `ours` | Only after a release: Werbot set it and has not turned it off yet. The background job is not over, or it gave up ([When a bucket cannot be read](#when-a-bucket-cannot-be-read)). |

**Release** shows how many objects keep their legal hold, by reason, before you confirm and after it, and **Download the list** saves their keys and versions. A released hold shows the number in the list of holds for as long as the recordings are there, also after the owner of the bucket has turned the legal holds off: Werbot does not ask the bucket again. For a hold that was released before 1.3 Werbot does not know what is locked, and it shows how many recordings that concerns. The API is `LegalHoldService.ListLeft`. When the organization is deleted, the event `organization.purged` has the numbers and up to 100 of the objects in `modules_left`; `ours` there is a legal hold of Werbot that the bucket did not let it turn off. When the bucket cannot be read during the deletion, the event names what may be locked.

S3 does not delete such an object, whatever the retention of the recording says. Werbot keeps the recording and tries to delete it again every day. If nobody needs the legal hold any more, the owner of the bucket turns it off, with a credential that has `s3:PutObjectLegalHold`:

```sh
aws s3api put-object-legal-hold --bucket BUCKET --key KEY --version-id=VERSION --legal-hold Status=OFF
```

For a whole list, with `ENDPOINT` as `https://s3.REGION.amazonaws.com` or the address of your storage:

```sh
tail -n +2 legal-hold-ID.tsv | tr '\t' '|' | while IFS='|' read -r key version reason; do
  aws s3api put-object-legal-hold --endpoint-url ENDPOINT --bucket BUCKET --key "$key" ${version:+--version-id="$version"} --legal-hold Status=OFF
done
```

An object of a recording from before the bucket had versions has no version in the list. The command then changes the newest version of the key.

Two things Werbot cannot see:

- **A legal hold set on an object that Werbot holds already.** It changes nothing in S3, so it ends with the hold of Werbot. Nobody else can rely on the legal hold of an object while Werbot holds it: for a hold of your own use a bucket of your own or a copy of the object.
- **A legal hold set in the moment between the question and the answer.** Werbot reads and sets in two requests, and S3 has none that does both. A legal hold that somebody else sets between them counts as Werbot's.

### When a bucket cannot be read

While the bucket of a held recording was removed, was replaced by another one or does not answer, Werbot cannot set or remove the S3 legal hold there. The hold itself is not affected: Werbot keeps the recording. The job of the hold, after its creation or its release, first locks or frees the recordings in other buckets. Then it tries the rest again after 1, 4 and 16 minutes and after that every hour, for as long as it takes.

A bucket that refuses with an S3 error code, for example `AccessDenied` because a permission is missing, is tried 25 times in about 20 days: after 1, 4 and 16 minutes, after an hour and then once a day. An error without an S3 error code, for example from a proxy in front of the bucket, counts as a refusal too when the answer is empty, plain text or well-formed XML. When it is any other HTML page, or breaks off, it counts as no answer: the job tries again every hour, without end. The same goes for a web page or other text that a proxy sends as a success: the code is `not an S3 answer`. An object that is gone from the bucket and should be locked counts as refused too. After the last attempt the audit log gets `legal_hold.given_up` with the case, the number of recordings and the code of the bucket, and the job ends. When another bucket of the same hold cannot be read at that time, the job tries both every hour. The 25 attempts are then over in less than a day, and after `legal_hold.given_up` the job goes on until the other bucket can be read.

Once the job has ended, the S3 legal holds stay as they are. After a release, turn them off in the bucket yourself. For an active hold, repair the permission and create a second hold with the same users, resources, window and session IDs.

When the waits reach an hour, about 20 minutes after the first attempt, the audit log gets `legal_hold.storage_unavailable` with the case, the number of recordings that wait and a code: that of the bucket, `timeout`, or `unavailable` for a bucket that was removed or replaced. It gets `legal_hold.storage_available`, with the number of recordings of the last attempt, once none waits any more; when the recordings that waited were deleted meanwhile, it does not. Set the old bucket again to end the wait ([Change or remove the bucket](/organization-data/#change-or-remove-the-bucket)). Until then the S3 legal hold on its objects stays as it was, also when the hold was released meanwhile.

A legal hold job can also fail because of the database, for example when a hold names so many recordings that reading them reaches the time limit of a statement. It is then tried 25 times over about 20 days and discarded. Only the server log shows this: `Job errored` (without `; retrying`) for `job_kind` `worm.hold_apply`, `worm.hold_release` or `worm.hold_again`.

Recordings that finish while the organization does not have the feature `worm` are kept by the hold in the Werbot database only. They get no S3 legal hold, also not when the feature returns; only the release of another hold that names them too adds it, for the holds that are left. To add it yourself, create a second hold with the same users, resources and window, and name the session IDs of recordings whose user or resource was deleted.

## Suspended and deleted organizations

An active legal hold refuses the deletion of an organization, by an owner and by an instance admin. Release it first. In a suspended organization, or one that waits for its deletion, holds can be read but not created or released. For a suspended organization with a hold, an instance admin resumes it first, then you release and delete. If a hold was created while the organization was being deleted, the purge waits for it: restore, release and delete again.

Retention of recordings waits while the organization waits for its deletion, and goes on while it is suspended. A lock that keeps recordings in the storage of the installation can move the date of the purge later. Before the purge, Werbot turns off the S3 legal holds that it set and that released holds left on objects. The others [stay](#legal-holds-that-stay). Objects that a lock still keeps stay in the bucket ([what stays](/organization-data/#what-stays)).

## License

Without the feature `worm` new recordings are not locked, and rules and holds cannot be created or changed. If only the [plan of the organization](/enterprise/#organizations-and-plans) lacks it, the page still shows the rules and holds left, and you can delete the rules and release the holds. Without it in the license the page shows none. Locks already set stay in the bucket until their date. Active holds keep working: retention still skips held recordings and the audit months of their windows.

When the license expires, rules can no longer be created or changed (`license expired`); **Delete** keeps working. Legal holds can still be created and released, and locks and holds keep working.

## Back to Community

Removing the Enterprise build keeps S3 retentions and legal holds on the objects: the bucket still refuses to delete them, and `recording.retention` keeps such recordings and tries again. An active legal hold stays in force in Community too. `recording.retention` deletes no recording of its organization, also none that the hold does not name, because only Enterprise knows which ones it names. `audit.retention` keeps the audit months of its window, and the organization cannot be deleted. A hold can be released in the Enterprise build or with SQL ([Legal holds after a move back to Community](/organizations/#legal-holds-after-a-move-back-to-community)). The rules are not used: new recordings are not locked, and a recording keeps the date that a rule gave it.

The trigger `ee_legal_hold_keep_session` on the `session` table stays in the database. When a user or resource is deleted, it still adds their sessions to the active holds that name them, so the holds are complete after a return to Enterprise. Community does not turn off S3 legal holds. To know later which ones Werbot set, keep the table `ee_legal_hold_object`: its rows with `origin` `ours` are those.

If you drop the tables `ee_legal_hold` and `ee_legal_hold_session` by hand, drop this trigger and its function first, or deleting a user or resource that has sessions fails.
