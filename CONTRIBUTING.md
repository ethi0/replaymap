# Contributing

Issues and pull requests are welcome. Bugs and requests live in
[GitHub Issues](https://github.com/ethi0/replaymap/issues); vulnerabilities go the private way described in
[SECURITY.md](SECURITY.md).

- **Bugs:** say what you ran (version, config or a cut-down copy of it), what you expected and what you saw.
- **Features:** open an issue first so we can agree on the shape before you write code.
- **Pull requests:** keep them small and focused on one change. Add or update a test when you change behaviour.

Before sending a pull request:

```bash
gofmt -l . && go vet ./... && go test ./...
go run . -config replaymap.example.yml -check
```

The project has no build step for the UI and one Go dependency (`yaml.v3`). Please keep it that way unless there is a
strong reason: no frontend frameworks, no extra services.

Code comments are short and say only what the code does not. User-facing behaviour is documented in `docs/`: a
new config key, flag, metric, address or chart value goes into the matching page (and the chart's README) in the
same change, and into `CHANGELOG.md`.

## Releasing

A release is a `v*` tag on `master`. The tag makes `.github/workflows/release.yml` build the image for amd64 and
arm64, push it to Docker Hub as `ethi0/replaymap:<version>` and `latest`, and then push the Helm chart to
`oci://ghcr.io/ethi0/charts/replaymap`. The image, the chart and the tag carry one version.

1. Set `version` and `appVersion` in `charts/replaymap/Chart.yaml`, and the image tag in
   `examples/kubernetes/replaymap.yaml` and `docs/kubernetes.md`.
2. Add `## <version> — <date>` to `CHANGELOG.md`: what a user will notice, not what changed in the code.
3. Commit to `master`.
4. Run `scripts/release.sh <version>`. It refuses to go on when the versions do not match or the tree is dirty,
   runs the checks, pushes, waits for CI to be green on that commit, tags, and waits until the image and the chart
   can be pulled anonymously.

A tag is never moved or reused: a mistake in a release is fixed by the next patch version.

By contributing you agree that your work is licensed under the [Apache License 2.0](LICENSE).
