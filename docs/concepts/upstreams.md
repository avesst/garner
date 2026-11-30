# Upstreams

An upstream is a place [sources](sources.md) sync from: a forge, from
which sources take release assets, or an OCI registry, from which they
copy images. Each source names one upstream, and the upstream's `type`
decides what kind of source it is.

| `type` | Upstream | Its sources sync |
|---|---|---|
| `github` | GitHub or GitHub Enterprise Server | Release assets |
| `forgejo`, `gitea` | Forgejo, or Gitea, which garner treats as Forgejo | Release attachments |
| `gitlab` | GitLab | Release links |
| `oci` | An OCI registry, such as ghcr.io, Docker Hub or a GitLab container registry | Image tags |

```yaml
upstreams:
  - name: github
    type: github                # github.com; set url for Enterprise Server
    token_env: GITHUB_TOKEN
  - name: gitlab
    type: gitlab
    url: https://gitlab.example.com
    token_file: /run/credentials/garner.service/gitlab
  - name: dockerhub
    type: oci
    url: https://registry-1.docker.io
    auth_hosts: [auth.docker.io]
    username: example-bot
    token_env: DOCKERHUB_TOKEN
```

## How it works

### Credentials

A token is optional for public repositories and images and required for
private ones. Give tokens read-only access. Secrets are never written in
the configuration file: use `token_file` or `token_env`; under systemd,
`LoadCredential=` is recommended (see [secrets](security.md#secrets)).

A token goes only to the upstream's own host, never to a host that a
response names:

- **Forges.** garner sends the token only to the forge's own scheme, host
  and port. A release link that points to another host is fetched without
  the token, and if that fails, the asset fails with an error. For a
  private repository on Forgejo or GitLab, set `url` to the address the
  forge puts in its links (Forgejo's `ROOT_URL`, GitLab's
  `external_url`), or downloads fail without the token.
- **Registries.** Registries hand out tokens from a token endpoint, which
  is often another host: `auth.docker.io` for Docker Hub, the GitLab host
  for a GitLab registry. garner sends credentials only to the registry's
  own host and to the hosts in `auth_hosts`. Layer downloads that
  redirect to a CDN, as ghcr.io's and Docker Hub's do, are fetched
  without credentials. Without credentials garner pulls anonymously.

### Rate limits

Upstreams limit how many requests a client makes. garner honours
`Retry-After` and the rate-limit headers, and makes at most
`max_concurrent` requests to one upstream at a time (4 by default).

- **Forges** report their remaining quota, which garner exports as
  `garner_upstream_ratelimit_remaining`. On GitHub, a token raises the
  limit from 60 requests an hour per IP address to 5,000 an hour for the
  token's user. 60 covers a few repositories, not an organization.
  Requests for releases that have not changed do not count against
  GitHub's limit when they carry a token.
- **Registries.** A `429` with a `Retry-After` of up to 2 minutes is
  waited out; a longer one fails the poll. Docker Hub limits anonymous
  pulls per address, so give a Docker Hub upstream credentials.

### Network

- TLS verification cannot be turned off. For an internal CA, set
  `ca_file`.
- `HTTPS_PROXY` and `NO_PROXY` apply by default; `proxy` sets a proxy for
  one upstream.

### How each forge differs

| | GitHub, GHES | Forgejo, Gitea | GitLab |
|---|---|---|---|
| Assets | Release assets, downloaded through the API, which works for private repositories | Release attachments | Release links, often to the Generic Package Registry or another host |
| Asset digest | Yes, on recent releases; used instead of checksum files | No | No |
| Asset upload times | Yes | Yes | No: `min_release_age` counts from the release only |
| Release time | `published_at` | `published_at` | The later of `created_at` and `released_at`, since `released_at` can be set to a past date |

## Why it works this way

- **Credentials stay on their host.** A release link or a token endpoint
  can point anywhere; sending a token only to the upstream itself, and to
  the token endpoints you name, keeps a crafted response from collecting
  it.
- **No TLS opt-out.** Downloads are trusted on the strength of TLS and
  checksums together; turning TLS off would leave the checksums as the
  only check, and they come over the same connection.
- **One list for forges and registries.** Connections share their keys
  (URL, credentials, CA, proxy, concurrency), and a further upstream type
  is one more `type` value.

## Limits

- Sync has been tested against GitHub, and against test servers that
  mimic the Forgejo, GitLab and GitHub Enterprise Server APIs, not yet
  against real instances of those.
- Registry sync with credentials against a real registry is not yet
  verified; anonymous sync from ghcr.io, Docker Hub and
  registry.gitlab.com is.

## See also

- [Sources](sources.md): what a source takes from its upstream
- [Syncing sources](../guides/sync-sources.md)
- [Container images guide](../guides/container-images.md)
- Configuration: [`upstreams`](../reference/configuration.md#upstreams)
