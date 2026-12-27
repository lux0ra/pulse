# YAML Collections, Chaining & Assertions

Pulse stores API request collections as version-controllable YAML files (`pulse.yaml`, `.pulse.yaml`, `*.pulse.yaml`, `api/*.yaml`, `collections/*.yaml`).

---

## Example Collection

```yaml
name: Auth & Profile API
base_url: http://localhost:8080
env: dev
headers:
  Accept: application/json
environments:
  dev:
    base_url: http://localhost:8080
  staging:
    base_url: https://staging.api.example.com
requests:
  - name: login
    method: POST
    url: "{{base_url}}/auth/login"
    body:
      email: "{{USER_EMAIL}}"
      password: "{{USER_PASSWORD}}"
    extract:
      auth_token:
        path: $.access_token
        secret: true   # masked in stdout, stderr, and disk cache
    assert:
      status: 200
      max_ms: 1000
      json:
        - path: $.access_token
          exists: true

  - name: profile
    method: GET
    url: "{{base_url}}/me"
    headers:
      Authorization: "Bearer {{auth_token}}"
    assert:
      status: 2xx
      headers:
        content-type: application/json
      json:
        - path: $.role
          equals: admin
        - path: $.permissions
          min_length: 1
```

## Running Collections

```bash
pulse run                             # auto-discovers pulse.yaml in project
pulse run api/auth.pulse.yaml --env staging
pulse run --only profile --verbose
pulse run --fail-fast --var base_url=http://127.0.0.1:9000
```

- **All passed:** emits a single line (`PASS 2/2 (41ms) Auth & Profile API [env:dev]`) and exits `0`.
- **Any failure:** prints only failing steps with exact `expect` vs `got` assertion diffs and cache `ref:r_xxxxxx`, and exits `5`.

## Variable Resolution Order (Lowest → Highest)

1. `.env` / `.env.<env>` / `.env.local` (gitignored, auto-redacted for sensitive names)
2. Process environment (`os.Environ()`)
3. Collection `vars`
4. Collection `environments.<env>`
5. CLI `--var key=val` overrides
6. Runtime `extract` values from earlier steps in the chain

## Contract Snapshots (`--snapshot`)

Track backend response schema drift without storing sensitive payload values:

```bash
pulse get https://api.example.com/v1/users --snapshot          # saves or checks .pulse/snapshots.json
pulse get https://api.example.com/v1/users --update-snapshot   # accepts intentional schema change
```
