# When versions are generated

Which packages a run works on, which of their versions it tries, and when. Read it to see
why a version isn't in aqua-registry-g2 yet, or what a line of `ar2 state` means. What ar2
does with one version once it tries it is in [Generating a version](generating-a-version.md).

The numbers a flag or aqua-registry-g2's `ar2.yaml` sets (`--limit`, `--time-budget`,
`breadth.versions`, `breadth.step` and `breadth.attempts`) aren't repeated here: see
`ar2 run --help` and `ar2.yaml`.

## Why a version isn't there yet

- It is held already, or the definition leaves it out: see [What counts as held](#what-counts-as-held).
- The package waits or is passed over: see [Packages that wait or are passed over](#packages-that-wait-or-are-passed-over).
- The package's turn hasn't come, or came and didn't reach the version: see
  [The order](#the-order), [A turn's share](#a-turns-share) and
  [When a history is walked](#when-a-history-is-walked).

## Terms

- The order: the sequence in which a run without package names gives packages a turn.
  `ignored_packages` and templates (packages aqua-registry-g2 serves only as a definition
  for others to use) are out of it.
- A turn: one package's place in a run. Each turn adds one to the package's count of turns.
- The lap: the count of turns the order is on. When every package in the order has had a
  turn on this lap, the lap moves on by one.
- The sweep: the newest versions of every package, read at the start of every run.
- New releases: the part of a run that works on packages whose sweep changed, before any
  turn.
- Walking a history: reading a package's versions newest first, page by page, past the
  ones the sweep sees, until the turn has enough to try or the last page is read.
- Held: what isn't generated again. See [What counts as held](#what-counts-as-held).

## The state

A run reads the state when it starts and writes it back when it ends, unless it was run
with `--skip-pr` or ended with an error (packages aqua-registry has gained are written at
the start either way). The state is the run's memory of the order. For
each package it holds:

- its count of turns
- its stars: the count when the package joined the state. Runs don't refresh it.
- what the package was found to hold the last time it was worked on: the versions the sweep
  saw, whether it held all of them, and whether it held its whole history
- when its history was last walked
- records that keep a version from being tried again: ties, versions that fail the same way
  every time, releases with no assets
- the wait after a download took too long

It doesn't hold the versions aqua-registry-g2 has: a run asks the repository for those. A
package aqua-registry has gained joins the state at the start of the next run. A run that
finds no state in the container registry starts from an empty one, and every package in
aqua-registry joins it with no turns. `ar2 init` reads every star count again, but it builds
the state anew, and every other record above is lost.

## A run, step by step

1. `ignored_packages` and templates are left out. A run naming packages keeps the templates.
2. The sweep asks GitHub for the 10 newest versions of every package the state holds a
   GitHub repository for, in a few large queries: releases, or tags for a package whose versions
   are tags (or whose versions needn't be releases, when the repository has none). A package it gets no answer for has no sweep. A package whose repository now
   answers to another name is moved to that name and isn't worked on in this run.
3. The environments versions are waiting for are tried again (see
   [Environments a version is waiting for](generating-a-version.md#environments-a-version-is-waiting-for)).
   This happens every run except with `--skip-pr`, for every package, outside `--limit`.
4. New releases. A package whose sweep saw versions other than the ones recorded the last
   time is worked on, in the order's sequence, before any turn. It costs no turn. What is
   tried is the swept versions that aren't held, within the package's
   [share](#a-turns-share). Left to their turn instead are packages whose history was never
   walked, packages with no sweep (both are walked on their turn), and the packages under
   [Packages that wait or are passed over](#packages-that-wait-or-are-passed-over).
   - When every swept version that isn't held was tried, the sweep is recorded, so the next
     run doesn't take the package here again. If some failed, the package no longer holds
     its whole history, and the walk on its turn tries them again.
   - When some weren't tried (their assets are still changing, or the share or the run ran
     out), the sweep isn't recorded, and the next run takes the package here again.
   - When the package couldn't be worked on at all (an error before any version, or its
     first pull request still open), the sweep is recorded too, and the package no longer
     holds its whole history: the walk on its turn tries again.
5. Turns. Packages are given a turn one at a time in the order. A package worked on in New
   releases doesn't take a turn in the same run, whether it succeeded or failed; one that had
   nothing to try does. On its turn, a package's history is walked if
   [any of the conditions](#when-a-history-is-walked) holds, and its missing versions are
   generated. Otherwise the turn does nothing.
6. No new work starts once `--limit` versions have been tried or `--time-budget` has passed
   since the run started. Turns also stop once the run has read 300 pages of history, or
   once fewer than 1500 of GitHub's REST API calls are left for the hour (when the count
   can't be read, the run goes on). A turn stopped for the API calls isn't counted.

## The order

1. Packages whose history was never walked, unless they are a lap ahead (below).
2. Then the fewest turns.
3. Then the most stars. A package the state holds no GitHub repository for comes after the
   others with the same turns: its star count is unknown rather than zero.
4. Then the name.

- A package aqua-registry has just gained, or one `ar2 add` puts in the state, joins at the
  lap's count. Its history was never walked, so it comes first, and the next run reaches it.
- A never-walked package that has had its turn on this lap waits for the rest, so one that
  fails every time takes one turn a lap. "This lap" here is counted over the walked packages
  in the order only, so a package that is out of the order doesn't hold it back.
- A package two or more turns behind the most turns in the order is moved up to that
  count, and so to the back of the lap. A package falls that far behind when it comes back
  into the order from `ignored_packages` or from being a template, or when New releases take
  it every run and it never gets to its turn.

## What counts as held

These versions aren't generated, and don't count as tried:

- the ones aqua-registry-g2 has
- the ones in an open pull request: the version's own, one waiting for a person, or one
  waiting for a definition
- the ones the definition leaves out: `version_filter`, `version_prefix`, a moving tag
  such as `latest`, and prereleases it doesn't want. Prereleases are wanted when the
  definition says so, or when the repository has nothing else. A package on a GitLab, Gitea
  or Forgejo instance never gets prereleases.
- the ones the definition covers with `no_asset` or `error_message`
- a release recorded as having no assets
- a version where every environment tied, until the definition or ar2's aqua changes. The
  change is noticed the next time the package is worked on.
- a version recorded as failing the same way every time, until the definition, ar2's aqua or
  ar2 changes

## A turn's share

- A package aqua-registry-g2 has fewer than `breadth.versions` of, counting merged versions
  only, is brought up to that many. One that has that many already gets `breadth.step` more.
  Both are counted from the newest down.
- A turn stops after `breadth.attempts` tries, or as many as it means to generate when that
  isn't set, and never goes past what is left of `--limit`.
- What is counted is tries, not versions generated. A package that fails before it reaches
  a version, such as one whose definition can't be read, uses one of the run's `--limit`.
- A download that takes too long, or assets that tie in every environment, ends the turn:
  the next version would fail the same way.
- A release still being uploaded isn't counted, and is left for a later turn (see
  [Choosing an asset for each environment](generating-a-version.md#choosing-an-asset-for-each-environment)).
  Neither is a release published less than 24 hours ago with no assets yet.
- A package aqua-registry-g2 has nothing of yet gets one pull request, the one that brings
  its definition. While that, or any pull request for it, is open, the package gets no share.

## When a history is walked

On a package's turn, its history is walked when any of these holds:

- it was never walked
- it was last walked more than 7 days ago. This finds what a sweep can't see: a release
  dated in the past, and a pull request closed without merging.
- it doesn't hold its whole history (below)
- it has no sweep
- the run names it
- a version recorded as failing the same way every time hasn't been tried with this ar2 and
  aqua yet

Otherwise the turn does nothing.

- A package holds its whole history when its last walk read to the last page and found
  nothing missing. That stops being true when:
  - in New releases, every swept version that wasn't held was tried and some failed, or the
    package couldn't be worked on at all (an error before any version, or its first pull
    request still open)
  - in New releases, the sweep returns 10 versions, some pass the definition's filters, and
    none of those is held: more than 10 may have been released at once
  - the definition changes
- A changed definition is noticed the next time the package's definition is read: in New
  releases, or on a turn that walks the history. A package that holds its whole history and
  was walked in the last 7 days does nothing on its next turn, even after its definition is
  fixed. A run naming the package reads it at once.
- A history is read from the newest version down, 100 versions a page, until the turn has
  as many missing versions as it tries or the last page is read. A package on a GitLab,
  Gitea or Forgejo instance is read the same way, in pages of the size the instance gives,
  and those pages count toward the run's 300.

## Packages that wait or are passed over

These take their turn and do nothing, and New releases leave them alone:

- A package whose download took too long. It ends that turn, and skips its next 1, 2, 4,
  ... laps, doubling up to 32. Its turns are still counted. Once a version is generated, the
  next wait starts from 1 again.
- A package with an open pull request for the whole package, the kind `ar2 add`,
  `ar2 regenerate`, `ar2 remove` and `ar2 tidy` open. A pull request for a version, one
  waiting for a person, or one waiting for a definition doesn't stop the turn: the versions
  in it count as held (except for a package aqua-registry-g2 has nothing of yet, under
  [A turn's share](#a-turns-share)).
- A package whose name moved in this run.

A package the state holds no GitHub repository for (one aqua-registry describes as an http
or go_install package, such as a package on GitLab or Codeberg) has its aqua-registry-g2
definition read on its turn, from the default branch:

- A definition on a GitLab, Gitea or Forgejo instance is generated from there, if every
  version is on the same instance and project and the definition names the host (GitLab's
  defaults to gitlab.com; Gitea and Forgejo have none). The state keeps no repository for
  it, so it is never swept, and its history is walked on every turn.
- A definition naming a GitHub repository has that repository taken into the state, and is
  generated from it in the same turn. From the next run it is like any other package, sweep
  included; its star count stays 0. The repository isn't taken when the definition's
  versions name different repositories, or when the definition reads its release or
  attestations from the repository its package name starts with (`github_release`, or any
  definition declaring attestations) and that isn't the repository it names.
- With no definition, a definition that only claims the name, a template, or a definition
  that fits neither of the above, nothing is generated, and its history stays never walked.

## A run naming packages

`ar2 run <package>...` works only on the named packages, in the order's sequence.

- There are no New releases. Every named package's history is walked on its turn.
- A package's share is what is left of `--limit`, not `breadth`, except that a package
  aqua-registry-g2 has nothing of yet still gets one pull request.
- A release still being uploaded isn't left for later.
- A package in `ignored_packages` is left out with a warning. The packages under
  [Packages that wait or are passed over](#packages-that-wait-or-are-passed-over) do
  nothing, named or not.
- The turn is counted only while the package is still waiting for this lap's turn (its
  count is at most the lap). One that has had this lap's turn is worked on without counting
  another.
- The state is written back whole when a run ends. A named run that overlaps a run of the
  order leaves the state of whichever finished last.

## Reading `ar2 state`

For a named package:

| Line | Meaning |
|---|---|
| `repository` | The GitHub repository the state holds for it. Not shown when there is none. |
| `stars` | The star count from when it joined the state. |
| `turns` | Its count of turns. |
| `turns past the lap` | Its turns minus the lap. 0: still waiting for this lap's turn. 1: has had it. Negative: out of the order (in `ignored_packages`, or a template), or kept from its turns by New releases every run. Any negative number is two or more behind the most turns, so a package in the order that shows one is moved to the back of the lap on the next run. |
| `holds every version swept` | Whether it held every version the sweep saw, the last time it was worked on (in New releases, or on a turn that walked). For a package with no sweep, whether it held what the walk read. A release seen since doesn't change it until the package is worked on again, so it is stale for a package that waits, is passed over, or whose turns do nothing. |
| `holds the whole history` | See [When a history is walked](#when-a-history-is-walked). |
| `history walked` | When the history was last walked, or `never`. |
| `versions last swept` | The record New releases compare the sweep with. It changes once the swept versions were all tried, or the package couldn't be worked on, so it can be older than the lines above. For a package with no sweep, it is what the walk read. |
| `fails the same way` | A version recorded as failing the same way every time, the ar2 it was recorded under, and why. |
| `moved to` | This name moved to the one shown. |
| `also held under` | An old name that moved to this one. |
| `not in the order: no run will reach it until it is added` | The state has no package by this name. One aqua-registry has just gained joins at the start of the next run; one aqua-registry doesn't have needs `ar2 add`. Shown beside `moved to`, the package is worked on under the new name. |

For the whole registry:

| Line | Meaning |
|---|---|
| `packages` | Packages the state holds, other than templates, including those in `ignored_packages`. |
| `holding every version` | Packages where both `holds every version swept` and `holds the whole history` are true. |
| `no run has reached` | Packages with no turns. |
| `history never walked` | Packages, other than templates, whose history was never walked. |
| `turns the order is on` | The lap: the fewest turns among the packages within one of the most. |
| `waiting for that turn` | Packages, other than templates, whose turns equal the lap. |
| `names moved to another` | Names that moved to another. |
| `served as templates` | Packages served as templates. |
| `written` | When the state was last written. |
