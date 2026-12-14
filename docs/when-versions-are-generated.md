# When versions are generated

Which package a run works on, which of its versions it tries, and when: the order, turns
and laps, the sweep, walking a history, and a run that names packages. Read it to see why a
version isn't in aqua-registry-g2 yet, or what a line of `ar2 state` means. What ar2 does
with one version once it tries it is in [Generating a version](generating-a-version.md).

The numbers a flag or aqua-registry-g2's `ar2.yaml` sets (`--limit`, `--time-budget`, and
`breadth`'s `versions`, `step` and `attempts`) aren't repeated here: see `ar2 run --help`
and `ar2.yaml`.

## The state

A run reads the state when it starts and writes it back when it ends. The state is the
run's memory of the order, kept for each package:

- how many turns it has had
- its stars: the count when the package joined the state. Runs don't refresh it. `ar2 init`
  reads every count again, but it builds the whole state anew, and the turns and every
  other record below are lost with it.
- the versions its last sweep saw, as of the last time it was worked on, and whether it then
  held all of them and its whole history
- when its history was last walked

It doesn't hold the versions aqua-registry-g2 has: a run asks the repository for those.
A package aqua-registry has gained joins the state at the start of the next run.

## A run, step by step

1. The packages in `ar2.yaml`'s `ignored_packages`, and the packages served as templates,
   are left out. A run naming packages keeps the templates.
2. The sweep asks GitHub for the 10 newest versions of every package the state holds a
   GitHub repository for, in a few large queries: releases, tags, or tags when the
   repository has no release. A package it gets no answer for has no sweep. A package
   whose repository now answers to another name is moved to that name, and isn't worked
   on in this run.
3. The environments versions are waiting for are tried again (see
   [Environments a version is waiting for](generating-a-version.md#environments-a-version-is-waiting-for)).
   This happens every run, outside the order and outside `--limit`.
4. New releases first. A package whose sweep saw versions other than the ones recorded
   last time is worked on before anything else, in the order's sequence. The versions tried
   are the ones the sweep saw that aren't held. This costs no turn. These packages are
   left to their turn instead: one whose history was never walked, one with no sweep (both
   are walked on their turn), one waiting after a download took too long, one whose name
   moved in this run, and one with an open pull request for the whole package (the ones
   `ar2 add`, `ar2 regenerate` and `ar2 remove` open).
5. Turns. Packages are given a turn one at a time in the order, and each turn adds one to
   the package's count. A package that tried something in step 4, or failed there, doesn't
   take a turn in the same run; one that had nothing to try does. On its turn a package's
   history is walked if any of the conditions under
   [When a history is walked](#when-a-history-is-walked) holds, and its missing versions
   are generated. Otherwise the turn does nothing.
6. No new work starts once `--limit` versions have been tried or `--time-budget` has passed
   since the run started. Turns also stop once the run has read 300 pages of history, or
   once fewer than 1500 of GitHub's REST API calls are left for the hour (when the count
   can't be read, the run goes on). A turn stopped for the API calls isn't counted.

## The order

Packages whose history was never walked come first, as long as they have had no more turns
than the lap below. Then the package with the fewest turns, then the one with more stars,
and then the name. Among packages with the same number of turns, a package the state holds
no GitHub repository for comes last: its star count is unknown rather than zero.

- The lap is the turn count the order is on. A run gives turns to the packages with the
  fewest first, so the counts in the order differ by at most one, and the lap is the lower
  of the two. When every package has had its turn, the lap moves on by one. This is the
  lap `ar2 state` shows.
- Whether a never-walked package is ahead of the lap is judged against a slightly
  different lap: the fewest turns among the walked packages in the order. Ignored packages
  don't count, and neither do templates in a run of the order: their counts stop while they
  are out.
- A package aqua-registry has just gained joins at the lap's count. Its history has never
  been walked, so it comes first.
- A package two or more turns behind the most turns in the order is moved up to that
  count, and so to the back of the lap. Usually no package is that far behind. One is
  after it comes back into the order, from `ignored_packages` or from being a template, or
  when new releases in step 4 take it every run and it never gets to its turn.

## What counts as held

These versions aren't generated, and don't count as tried:

- the ones aqua-registry-g2 has
- the ones in an open pull request: the version's own, one waiting for a person, or one
  waiting for a definition
- the ones the definition leaves out: `version_filter`, `version_prefix`, a moving tag
  such as `latest`, and prereleases it doesn't want. Prereleases are wanted when the
  definition says so, or when the repository has nothing else.
- the ones the definition covers with `no_asset` or `error_message`
- a release recorded as having no assets
- a version where every environment tied, until the definition or ar2's aqua changes
- a version recorded as failing the same way every time, until the definition, aqua or ar2
  changes

## A turn's share

- A package aqua-registry-g2 holds fewer than `breadth.versions` of is brought up to that
  many. One that holds that many already gets `breadth.step` more. Both are counted from the
  newest down.
- A turn stops after `breadth.attempts` tries, or as many as it means to generate when that
  isn't set.
- What is counted is tries, not versions generated. A package that fails before reaching
  any version, such as one whose definition can't be read, counts as one try.
- Two kinds of release aren't counted, and are left for a later turn: one whose assets are
  still changing, and one published less than 24 hours ago with no assets yet.
- A package aqua-registry-g2 holds nothing of yet gets one pull request, the one that
  brings its definition. Its other versions wait until that merges.

## When a history is walked

On a package's turn, its history is walked when any of these holds:

- it was never walked
- it was last walked more than 7 days ago
- it doesn't hold its whole history (below)
- it has no sweep
- the run names it
- a version recorded as failing the same way every time hasn't been tried with this ar2 and
  aqua yet

Details:

- A package holds its whole history when its last walk read to the last page and found
  nothing missing. That stops being true when a version in step 4 fails, or step 4 stops
  before generating anything (the definition can't be read, or the first pull request is
  still open); when the sweep returns 10 versions, some pass the definition's filters and
  none of those is held (more than 10 may have been released at once); or when the
  definition changes.
- A changed definition is noticed the next time the package's definition is read: when a
  new release is worked on in step 4, or on a turn that walks the history, such as the
  weekly one. A package that holds its whole history and was walked in the last 7 days does
  nothing on its next turn, even after its definition is fixed. A tie or a same-failure
  record that the change clears is cleared at the same time. A run naming the package reads
  it at once.
- A history is read from the newest version down, 100 versions a page, until the turn has
  as many missing versions as it tries or the last page is read. A package on a GitLab,
  Gitea or Forgejo instance is read the same way, in pages of the size the instance gives,
  and those pages count toward the run's 300.
- The walk every 7 days is for what a sweep can't see: a release dated in the past, and a
  pull request closed without merging.

## What step 4 records

At the end of step 4, a package whose swept versions are all held has the sweep recorded,
so the next run doesn't take it in step 4 again. If some versions weren't tried yet (their
assets are still changing, or the turn or the run ran out), nothing is recorded and the
next run tries them in step 4 again. If what is left failed, the sweep is recorded, the
package no longer holds its whole history, and the walk on its next turn tries again.

## Packages that wait or are passed over

- A package whose download took too long ends its turn there, and skips its next 1, 2, 4,
  ... laps, doubling up to 32. Its turns are still counted. While it waits, new releases
  aren't generated in step 4 either. Once a version is generated, the next wait starts from
  1 again.
- A package whose name moved in this run, and one with an open pull request for the whole
  package (from `ar2 add`, `ar2 regenerate` or `ar2 remove`), take their turn and do
  nothing. An open pull request for a version, one waiting for a person, or one waiting for
  a definition doesn't stop the turn: the versions in it count as held.
- A package the state holds no GitHub repository for (one aqua-registry describes as an
  http or go_install package, such as a package on GitLab or Codeberg) has its
  aqua-registry-g2 definition read on its turn, from the default branch.
  - A definition on a GitLab, Gitea or Forgejo instance is generated from there, if every
    version is on the same instance and project and the host is known (only GitLab's
    defaults to gitlab.com). The state keeps no repository for it, so it is never swept,
    and its history is walked on every turn.
  - A definition naming a GitHub repository has that repository taken into the state, and
    is generated from it in the same turn. From the next run it is like any other package,
    sweep included; its star count stays 0. The repository isn't taken when the
    definition's versions name different repositories, or when the release or the
    artifact attestations are read from the repository the package's name begins with
    (`github_release`, or any definition declaring attestations) and that isn't the
    definition's.
  - With no definition, a claim, a template, or a definition that fits none of the above,
    nothing is generated.

## A run naming packages

`ar2 run <package>...` works only on the named packages, in the order's sequence.

- There is no step 4. Every named package's history is walked on its turn.
- One package's share is the run's whole `--limit`, not `breadth`.
- A release whose assets changed in the last hour isn't left for later.
- A package waiting after a download took too long, one with an open pull request for the
  whole package, and one whose name moved in this run do nothing, named or not.
- The turn is counted only while the package is still waiting for this lap's turn (its
  count is at most the lap). One that has had this lap's turn is worked on without
  counting another: counted, it would be two ahead of the packages still waiting, and the
  next run of the order would move all of them to the back of the lap.
- The state is written back whole when a run ends. A named run that overlaps a run of the
  order leaves the state of whichever finished last.

## Reading `ar2 state`

For a named package:

| Line | Meaning |
|---|---|
| `repository` | The GitHub repository the state holds for it. Not shown when there is none. |
| `stars` | The star count from when it joined the state (see [The state](#the-state)). |
| `turns` | The turns it has had. |
| `behind the order by` | Its turns minus the lap. 0: still waiting for this lap's turn. 1: has had it. Negative: out of the order (in `ignored_packages`, or served as a template), or kept from its turns by step 4 every run. Either way it joins at the back of the lap when the order reaches it. |
| `holds every version swept` | Whether it held every version its sweep saw, the last time it was worked on (in step 4 or on a turn that walked). A release the sweep has seen since doesn't change it until the package is worked on again, so it is stale for a package with an open pull request, one that waits, or one whose turns do nothing. |
| `holds the whole history` | See [When a history is walked](#when-a-history-is-walked). |
| `history walked` | When the history was last walked, or `never`. A package with no repository that its definition can't be generated from stays `never`. |
| `versions last swept` | The record step 4 compares the sweep with. |
| `fails the same way` | A version recorded as failing the same way every time, the ar2 it was recorded under, and why. |
| `also held under` / `moved to` | A name that moved to another. |
| `not in the order: no run will reach it until it is added` | The state has no package by this name. One aqua-registry has just gained joins at the start of the next run; one aqua-registry doesn't have needs `ar2 add`. Shown beside `moved to`, the package is worked on under the new name. |

For the whole registry:

| Line | Meaning |
|---|---|
| `packages in the order` | Packages that aren't templates, including those in `ignored_packages`. |
| `holding every version` | Packages where both `holds every version swept` and `holds the whole history` are true, as of their last time worked on. |
| `no run has reached` | Packages with no turns. A package that joins later joins at the lap's count, so it isn't one of them. |
| `history never walked` | Packages that aren't templates whose history was never walked. A package with no repository that its definition can't be generated from stays here. |
| `turns the order is on` | The lap. |
| `waiting for that turn` | Packages still waiting for this lap's turn. |
| `names moved to another` | Names that moved to another. |
| `served as templates` | Packages served as templates. |
| `written` | When the state was last written. |
