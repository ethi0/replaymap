# Contributing

Issues and pull requests are welcome.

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

Code comments are short and say only what the code does not. User-facing behaviour is documented in `docs/`.

By contributing you agree that your work is licensed under the [Apache License 2.0](LICENSE).
