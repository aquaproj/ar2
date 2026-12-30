# Generating a version

What ar2 does with one version of one package: which asset it picks for each environment,
what it checks, what it writes, and what happens to the pull request and the issues when
something can't be decided or doesn't verify. Which versions get generated, and when, is in
[When versions are generated](when-versions-are-generated.md).

A version becomes one `registry.json` in aqua-registry-g2, generated from the release's own
asset list. The package's
`registry.yaml` holds only what the release can't tell: a filter, the path of a command in
an archive, who signs it.

## Choosing an asset for each environment

An environment is an os, an arch and, on Linux, a libc.

- The candidates are the release's assets, narrowed by the definition's `all_assets_filter`
  and, for a range of versions, `asset_filters`. Checksum files, signatures and attestations
  are never candidates, and neither is an asset whose upload didn't finish.
- A release whose assets changed in the last hour is left for a later run, since its upload
  may still be going on. A run that names the package doesn't wait.
- The os, arch and libc are read from each asset's name. `.exe`, `.dmg` and `.pkg` say the
  os, `alpine` says linux with musl, and `gnu` / `glibc` / `musl` say the libc. A name that
  says no libc gives no `variants`, except that a build named `static` beside one that isn't
  is taken as musl and the other as glibc.
- When an environment has more than one candidate, the first of these that tells them apart
  decides:
  1. An archive over a raw file.
  2. The closer match of the name.
  3. The build over a file named after it, such as its SBOM.
  4. The name with the version in it over the same name without (`ko_0.15.4_Darwin_x86_64.tar.gz`
     over `ko_Darwin_x86_64.tar.gz`).
  5. The asset named for a command of the package and nothing more (`kcp_...` over
     `kcp-front-proxy_...`).
  6. The format the definition declares for the environment, or else a fixed order that
     starts with `tar.gz`. These are the same build in two formats.
- A macOS asset whose name says no arch serves both amd64 and arm64, unless an asset naming
  the arch is there. A Linux or Windows one serves amd64.
- macOS and Windows on arm64 without an arm64 build get the amd64 build, with `rosetta2` /
  `windows_arm_emulation`.
- When a name's arch is ambiguous (`arm` that may be 32-bit, or an amd64 build that may run
  only on arm64), the downloaded binary's header decides. If it doesn't match, macOS and
  Windows on arm64 fall back to the amd64 build, and a Linux environment is left without one.
- An asset whose name says no os can be placed in an environment by the definition's
  `asset_rules`. That replaces whatever the name would have picked.

Candidates that none of the above tells apart are a tie. The environment is left out, and
the version is generated for the others. The fix is a filter in the definition that keeps
only the right asset.

`supported_envs` doesn't keep an asset out: a build whose name says its arch is taken
whatever the list says. What the list decides is narrower: a tie, or an asset whose name
says no arch, in an environment outside it is dropped without a word, and an environment in
it is the one a new version waits for when its asset isn't there yet (see
[Environments a version is waiting for](#environments-a-version-is-waiting-for)).

## The files in the asset

The archive is opened, and the command is the one file that matches `files[].name` and can
be run: an ELF, Mach-O or PE binary, a script starting with `#!`, or on Windows a `.bat`,
`.cmd` or `.ps1`. That file is written as `src`. If there is none, or more than one, the
environment is left out. A `src` the definition writes is used as it is when the archive has
it.

- A raw asset is the command itself. One that can't be run waits for a person.
- A format the machine can't open (a `.dmg` or `.pkg` on Linux) isn't opened: its checksum
  and signature are checked, and its `files` aren't.
- A `src` that changed from the version before doesn't stop auto-merge.

## What registry.yaml keeps

When ar2 first takes a package over from [aqua-registry](https://github.com/aquaproj/aqua-registry),
it writes the package's `registry.yaml` from aqua-registry's definition, keeping only what a
release can't be read for. A person edits it from then on.

- Kept: the name, type and repository, `version_prefix` and `version_filter`, the
  description and link, `files`, aliases, the signing and attestation settings, and
  `supported_envs`.
- `all_assets_filter`, `asset_filters` and `asset_rules` come from aqua-registry's scaffold
  settings or are made from its asset name templates.
- If the definition doesn't say who signs the releases, the signer of the release ar2
  looked at is written into it. Every later version is verified against that signer.
- Dropped: the checksum settings other than the ones that turn off or loosen the check of a
  signed checksum file or say who signs it (see below), `replacements` that are spellings ar2 already reads,
  `overrides` that only select an environment, and a `format` the asset name already says.
  `ar2 tidy` also takes out the asset of a libc variant whose name says the libc.
- Only `github_release` is trimmed. A definition of another type is kept as it is, except
  that the checksum settings of the definition and of its `version_overrides` are dropped:
  all of them, or, when a `version_override` makes some versions `github_release`, all but
  the ones that turn off or loosen the check.

## Checksums and signatures

- Every entry carries the digest of the asset itself. A digest that differs from the one
  GitHub reports is treated as tampering.
- A cosign signature or bundle beside an asset is verified, and the signer it names (the
  workflow, the issuer and the repository the run belonged to) is written into the entry.
  A signer other than the one the definition names fails verification, which is treated as
  tampering. Signing settings the definition writes win over what is inferred. minisign is
  never inferred.
- SLSA provenance is inferred when the definition says nothing about it: the asset's own,
  or else the one for the whole release. A packslip bundle is inferred too.

### Who signs a package

A signature beside an asset, a checksum file's signature, a provenance that is a Sigstore
bundle and a packslip bundle all name their signer in the certificate the release carries.
Anyone who can change the release can sign it as themselves, so that signer is held to who
signs the package before the version is generated:

- By default, the signer is a GitHub Actions run of the package's own repository: the
  issuer is GitHub Actions', the certificate says the run belonged to the repository the
  definition names (compared ignoring case), and the identity is a workflow on github.com.
  The workflow can be anywhere, so a release signed by a reusable workflow in another
  repository passes; the same workflow run from another repository doesn't. A certificate
  that doesn't say which repository the run belonged to passes only when the workflow is in
  the package's repository.
- A definition says otherwise where that isn't who signs: a service account or a person,
  or a repository the package was renamed or moved from.
  - For a checksum file, in `checksum.cosign.opts`: `--certificate-identity` or
    `--certificate-identity-regexp`, `--certificate-oidc-issuer`, and
    `--certificate-github-workflow-repository`, each followed by its value. `{{.Version}}`
    and `{{trimV .Version}}` in them are filled in.
  - For a packslip bundle, `packslip.identity_prefix` and `packslip.issuer`. There is no
    field for the repository the run belonged to, so it is always the package's.
  - For a signature beside an asset, the asset's cosign settings, which then aren't
    inferred.
  - A missing issuer means GitHub Actions'.
- A signer that doesn't match isn't dropped as a guess that was wrong. The version isn't
  generated and is reported as tampered with; an environment that was waited for is
  reported the same way. A signature made with a key is left as it was.
- A signer that can't be read off the release isn't assumed. The certificate or bundle of a
  cosign signature, or a packslip bundle, that didn't download stops the version, which is
  tried again on the next run. For a cosign
  signature whose certificate or bundle downloaded and can't be read, cosign is given who
  signs the package (the repository too, for a GitHub Actions run) and checks the signature
  against it, and a failure is treated as tampering. A packslip bundle that downloaded and
  can't be read is treated as tampering.
- The signer is read off the release again just before cosign verifies, also in
  `ar2 test`, and held to the same thing: a definition's exact identity stays, and cosign
  is told to check the repository the run belonged to.
- GitHub artifact attestations aren't inferred. If the definition declares them and the
  release has none, the entry goes without them and the version waits for a person.
- A checksum file signed with cosign is verified, and every entry's digest is held to it. A
  checksum file nobody signed vouches for nothing and isn't read. One signed by someone
  other than who signs the package is left alone when it lists other files and none of the
  entries' assets, such as the checksum file of another product in the same release;
  otherwise it stops the version as above.
- `checksum.cosign.enabled: false` in the definition or a `version_override` turns that
  check off for the versions it applies to: the checksum file isn't read, and each entry is held to the
  digest GitHub reports where it reports one, or carries the digest taken when it was
  generated. It is for a release whose signature can't be verified any more, such as one
  made with a certificate today's trusted root no longer vouches for.
- `--insecure-ignore-sct` and `--insecure-ignore-tlog` in `checksum.cosign.opts` are passed
  to cosign when it verifies the checksum file, and the flags saying who signs it are what
  the signer read off it is held to (see above). Nothing else in the checksum settings is
  read: the checksum file and its signature are found in the release.
- Both are read only at the top of the definition and in `version_overrides`, not in an
  environment's `overrides`. A `version_override` that says anything under `checksum`
  replaces the definition's checksum settings as a whole, so the definition's don't apply
  to its versions.
- In a definition any version of which is a `github_release`, `ar2 tidy` and the conversion
  keep these settings there. `ar2 tidy` drops the rest of the checksum settings. Where the
  definition keeps some and a `version_override`'s own checksum settings said nothing about
  signing, the override is left with `checksum.cosign.enabled: true`: its versions go on
  checking the signature without the definition's settings, as they did.
- Signatures and signed checksum files are inferred only for releases on GitHub, not on
  GitLab or the other forges.

## libc

Two things are recorded, and aqua picks the entry when it installs:

- `variants`: the libc the asset's name says.
- `linked_libc`: the libc the binary is actually linked against, read from it: `static`,
  `glibc` or `musl`.

A release naming both a glibc and a musl build has no entry without `variants`. When no
entry matches the machine's libc, aqua uses a `static` one.

## When something goes wrong

| What happened | Pull request | Auto-merge | Issue |
|---|---|---|---|
| A server error, a rate limit, a dropped connection | None; tried again later | - | `transient-failure`, once the same version has failed 3 runs in a row |
| A digest, a signature or a signed checksum that doesn't match | None: the whole version stops | - | `integrity` |
| A tie, or no single runnable file, in an environment | Opened without the environment | On | `missing-environment` |
| The release has nothing for an environment | Opened without the environment | On | None |
| Something that needs a person (below) | Opened, labelled `needs-review` | Off | None |
| Every environment ties | None, until the definition or ar2's aqua changes | - | `missing-environment` |
| Nothing can be published, and an archive lacks a file the definition names | One per package, labelled `needs-definition` | Off | None |
| The release has assets for no environment, or all of them are refused | None, until the definition, ar2 or its aqua changes | - | None |
| The release has no assets at all, a day after it was published | None, and the version isn't tried again | - | None |
| The pull request changes a `registry.json` already published | Labelled `replaces-published` | Off | None |

- An environment the version before had is never just left out. A new release waits for it
  (next section). Otherwise the version is left for a person, as one covering fewer
  environments.
- For a type other than `github_release`, an asset refused by the server may be a mistake
  in the definition, so it goes to the `missing-environment` issue.
- What needs a person: the version can be verified with less than the one before it, covers
  fewer environments, gains an environment through an asset named unlike the others, has a
  raw asset that can't be run, lacks attestations the definition declares, or had a check
  that couldn't run. So does a package taken over from aqua-registry with a
  `version_constraint` that couldn't be converted, or without a definition there. Once a
  package is in the registry, its versions waiting for a person share one pull request.
- An environment gained through an asset named like the others merges itself.
- A transient failure is counted per version. The count starts again when the version
  succeeds or fails for another reason.
- The exception to `replaces-published` is a pull request that only adds the entries a
  file was waiting for, or takes them out of `pending`, and leaves every published entry as
  it was. It merges itself, unless an entry it adds needs a person.

## Environments a version is waiting for

Right after a release, some assets may not be uploaded yet. A version isn't held back for
them.

- This applies to a new release only: one published in the last 3 days, or for a package
  whose versions are tags, one newer than every version the registry holds of its major
  version (of every version, when it holds none of that major). A patch of an older line, such
  as an LTS release of Node.js, is new too. Lines kept by minor version aren't told apart:
  Go's go1.26.x isn't new while go1.27.x is held. It applies only
  to an environment the version before had, whose asset isn't in the release or is refused.
  A tie, a wrong arch or a missing file is handled as above.
- The environments ar2 could get are published. The rest are recorded in the file's
  `pending`, with a deadline 3 days after the version was first generated, which is never
  extended. They aren't a reason to wait for a person.
- Until the deadline, each run tries them again if an hour has passed since the last try.
  An environment it can get is added by a pull request (one per version) that merges itself
  unless an entry it adds needs a person.
- An asset that turns up but fails its checksum or signature, after an hour for an upload
  in progress to finish, is taken out of `pending` and goes to the `missing-environment`
  issue at once.
- Closing the pull request that takes an environment out of `pending` without merging it
  keeps waiting for it: ar2 doesn't take that environment out again for the version, adds it
  if its asset passes, and says it in the issue at the deadline if it doesn't come. Closing it
  during a run, or with the state lost, can take it out once more.
- An environment still pending at the deadline goes to the `missing-environment` issue and
  isn't tried again. One whose pull request is still open then stays with that pull request
  instead. A version merged after its deadline has what it still had pending put in the
  issue by the next run.
- The next version counts an environment pending in the one before it as one it had.
- macOS and Windows on arm64 that had their own build wait for it rather than taking the
  amd64 build, until 24 hours before the deadline.
- A version a person generates again never has `pending`.

## The issues

There is one issue per package for each label: `missing-environment`, `integrity` and
`transient-failure`. While it is open, ar2 adds a comment to it rather than opening another,
and records which versions and environments it is about in a part the rendered issue
doesn't show.

`ar2 close-issues` closes an issue once everything it records is resolved:

- `missing-environment`: the served `registry.json` has the environment again, which is
  what generating the version again under a fixed definition does.
- `integrity` and `transient-failure`: the version is served.

A version taken out of the registry doesn't resolve its `missing-environment` issue: a
person closes it. An issue without the record, one written before ar2 kept it, stays open.
