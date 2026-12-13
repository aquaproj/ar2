# AGENTS.md

ar2 generates and checks [aqua-registry-g2](https://github.com/aquaproj/aqua-registry-g2).
Its users are that registry's maintainers, who run it through the registry's workflows.

## Documentation

- [docs/](docs) is for people: what ar2 does as seen from outside -- what it generates, what
  it checks, when it waits for a person, when it opens an issue. Write it briefly; a
  maintainer reads it to understand a pull request or an issue, not the code.
- Why the code is the way it is -- intent, alternatives turned down, where a value comes
  from -- goes in a code comment beside the code. Don't write the same thing in both.
- docs/ names no functions or file paths, and no value a flag or `ar2.yaml` can change: point
  to `--help` or the setting instead. A value fixed in the code that is itself part of the
  behaviour (a deadline, a number of tries) is written.
- How to use a command is its `Long:` help. docs/ doesn't repeat it.
- A pull request that changes behaviour or a fixed value docs/ describes fixes docs/ in the
  same pull request.
- aqua-registry-g2's documents and skills link to docs/ rather than restate ar2's behaviour.
- Documents are in English.
