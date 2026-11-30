# Sources

A source is something garner watches for new releases and publishes on
its own, so nobody has to upload them. Each source names an
[upstream](upstreams.md), and the upstream's type makes it one of two
kinds:

- a **forge source**: one repository, a GitHub or Forgejo organization, or
  a GitLab group, whose release assets garner takes `.deb` and `.rpm`
  files from.
- a **registry source**: one image on a registry such as ghcr.io or Docker
  Hub, whose tags garner copies. garner is not a pull-through cache: it
  stores only the images a source names, and only the tags that source
  selects.

```yaml
sources:
  - name: tool
    upstream: github
    repo: example-org/tool
  - name: alpine
    upstream: dockerhub
    image: library/alpine
    tags: ["3.22", "3.22.*"]
  - name: tool-image
    upstream: ghcr
    image: example-org/tool
    tags: ["v*"]
    as: team/tool               # the name garner serves it under
```

Both kinds deliver through the same [ingest](ingest.md) as uploads, so
ownership, conflicts and retention work the same way.

## How it works

### Polling

garner polls each source every hour by default (`poll_interval`), with
10 % of random jitter so sources don't all poll at once. A new source, at
start or after a reload, polls for the first time within 30 seconds.
`garner sync <source>` polls it at once.

Polls are cheap when nothing changed: garner sends the forge's ETags back,
and the forge answers "not modified".

A reload restarts only the sources whose settings changed, including the
defaults they inherit and their upstream's settings. Others
keep their schedule. A sync in progress on a changed or removed source is
stopped, and the next run picks up where it left off.

### What a forge source can sync

| Source | GitHub, GHES | Forgejo, Gitea | GitLab |
|---|---|---|---|
| One repository | `repo: owner/name` | `repo: owner/name` | `repo: group/sub/project` |
| Every repository of an owner | `org:` | `org:` | `group:`, with subgroups unless `recursive: false` |

For `org` and `group` sources, garner fetches the list of repositories on
every poll, so new ones are included automatically. `include` and
`exclude` filter them by name. Archived repositories and forks are
skipped unless `archived: true` or `forks: true`. On GitLab, projects
shared into the group from other namespaces are not synced.

Repositories without matching assets are listed in `garner status --json`, so a
typo in an asset rule shows up.

### Which releases a forge source takes

- **The first run** takes only the latest release of each repository that
  has assets garner can use, so adding a source does not import years of
  history.
- **Later runs** take every release published since the last one
  processed, in the order the forge published them.
- **Drafts** are never taken. **Pre-releases** are skipped unless
  `prereleases: true`.
- **A release without package assets yet** is not marked done: CI
  pipelines often create a release first and attach files afterwards.
  garner waits for its assets until a newer release appears.
- **A release that was processed** is never processed again, even if its
  date is edited. Assets attached to it later are not picked up.
- **A release deleted upstream** leaves its packages in garner; retention
  removes them in time.

### Which tags a registry source takes

Each poll lists the image's tags, keeps those that match `tags`, and asks
the registry which digest each points at. A digest garner does not have
is downloaded whole: the manifest or index, every platform of an index,
and every layer, each checked against its digest. Layers garner already
has, from any image, are not downloaded again.

- **A tag that moves upstream moves in garner.** The digest it pointed at
  becomes untagged and stays pullable until `formats.oci.retention` (or the
  source's `retention`) ages it out.
- **A tag deleted upstream stays** in garner.
- **The first run takes every matching tag**, so keep `tags` narrow.
- **A tag moves only when upstream moves it.** After a rollback, or after
  an admin deletes the tag in garner, it stays as it is until upstream
  points it at a new digest.
- **A digest garner has removed is not copied again**, whether retention,
  a rollback or a delete removed it.

`as` sets the name garner serves the image under; without it, the image
keeps its path (`library/alpine`). The name is owned like a package name,
and `owns:` on a registry source reserves image names. Two registry
sources may not serve the same name.

### Waiting before publishing: `min_release_age`

With `min_release_age` set, a source processes a release only once it is
that old, for example `336h` for two weeks. If a release is compromised
and upstream pulls it during the wait, garner never publishes it.

- A younger release is **deferred**: `garner status` lists it with the
  time it becomes eligible, and the metric
  `garner_sync_releases_deferred` counts it.
- A release that upstream pulls or turns into a draft during the wait is
  dropped.
- On its first run, a source takes the newest release that is already old
  enough; newer ones follow as they age.
- **For images**, the wait runs from when garner **first saw** a digest
  under a tag: registries record no push time, and an image's own
  creation date is often fixed for reproducible builds. Each poll applies
  the newest digest under the tag that is old enough. A tag that moves
  more often than the wait still advances, lagging by about that age. A
  digest that upstream withdraws before it is old enough, by moving the
  tag back, is never applied.
- For an urgent fix, `garner sync <source> --ignore-age <tag>` lets one
  release through. It needs both the `publish` and `admin` scopes, and is
  logged with the token's name.

Uploads and pushes are never delayed.

### Checking what is downloaded

Every asset is checked against a checksum when one exists: the digest
the forge reports for the asset, or a checksum file in the release
(`checksums.txt`, `SHA256SUMS`, `*.sha256` and similar, or the names in
`checksums:`). A mismatch rejects the asset.

- `verify: opportunistic`, the default, accepts an asset without any
  checksum and marks it unverified.
- `verify: required` rejects it.

Registry images are always checked: every manifest and layer is named by
its digest.

### Approval

With `approval: manual`, everything the source delivers is stored but
**held** until `garner approve`. See
[ingest](ingest.md#manual-approval).

### Settings and defaults

`retention`, `poll_interval`, `verify`, `approval`, `prereleases` and
`min_release_age` can be set in `defaults` for every source, and
overridden per source.

## Why it works this way

- **Only new releases.** Starting from the latest release keeps a new
  source from flooding the repository, and following publish order rather
  than comparing tags works for projects whose tags are not versions
  (`nightly`, `2026-05-release`).
- **Releases are processed once.** A repository changes only by new
  releases. A file that changed under an existing release would be a
  different package under the same version, which hosts that installed
  the first would never pick up.
- **Polling.** It needs no setup on the forge side and works through
  firewalls, and ETags keep it cheap.
- **Whole indexes.** Copying every platform keeps the index's digest, and
  any signature over it, valid. Picking platforms would rewrite the index
  and change its digest.
- **First sight, not image date.** The only time garner can trust for a
  digest is its own.
- **Selected tags only.** A pull-through cache stores whatever anyone
  pulls; garner stores what the configuration names, so the registry's
  contents are reviewed in git like the rest of the configuration.

## Limits

- garner has no webhook endpoint: a release appears after the next poll,
  or at once with `garner sync <source>`.
- Upstream signatures (OpenPGP, Sigstore, GitHub attestations) are not
  checked yet, only checksums. A checksum protects against corruption,
  not against a release replaced by someone who can also replace its
  checksum file. `min_release_age` reduces that risk.
- Releases are listed newest first and garner stops at the last one it
  processed. A release created long before it is published, such as a
  draft kept for weeks, can sort below that point and be missed.
- Platforms cannot be filtered: a multi-platform image is copied with all
  its platforms.
- cosign signatures are copied only as ordinary tags, if `tags` matches
  them; garner does not check them.
- `min_release_age` against a real registry is not yet verified.
- A source's packages are owned by the source. Reserve its names with
  `owns:` so an upload cannot claim them first; see
  [ownership](ownership.md#reserving-names-for-a-source).

## See also

- [Upstreams](upstreams.md): the forges and registries sources sync from
- [Container images](formats/oci.md): how images are stored and served
- [Syncing sources](../guides/sync-sources.md): a guide to setting them up
- Configuration: [`sources`](../reference/configuration.md#sources),
  [registry sources](../reference/configuration.md#registry-sources),
  [`defaults`](../reference/configuration.md#defaults),
  [minimum release age](../reference/configuration.md#minimum-release-age)
