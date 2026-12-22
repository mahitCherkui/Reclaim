# Contributing

You need Docker, kind, kubectl, Go and Python 3. C++ is built and tested in a container.

```bash
make test
```

```bash
make install e2e
```

`make help` lists everything else.

- Write tests with the code. A bug fix starts with a test that fails.
- Run `make format format-check lint-chart vulncheck` before you open a pull request.
- After changing `proto/` or `operator/api/`, run `make tools generate`.
- Explain decisions that are hard to undo in `docs/decisions/`: context, choice, tradeoff.
- Every number in the documentation must come from a script here, with its raw data in `results/`. Bad results stay.
- Keep dependencies few.
