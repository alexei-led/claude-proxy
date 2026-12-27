# Quota endpoint

`GET /_proxy/quota` returns the last known plan usage of each account behind this proxy.
A local client, such as claude-model-router, can use it to avoid an account that is near its limit.
The proxy only reports. It does not change a route because of quota.
An account here is one upstream in the configuration. Two upstreams that use the same plan have separate readings.

The endpoint is available in v0.10.0 and later. It needs no configuration.

## Request

The access rules are the same as for `GET /v1/models`:

- Send the local access token once, in `X-Claude-Proxy-Key`. If it is missing or wrong, the reply is 401.
- `Host` must be the listen address. `Origin` and `Sec-Fetch-*` headers are not permitted. If not, the reply is 403.
- Do not send cookies, or credentials in the query string. If you do, the reply is 400.
- Use `GET`. Other methods get 405.

`claude-proxy run` and `connect` put the address in `ANTHROPIC_BASE_URL` and the token in `ANTHROPIC_CUSTOM_HEADERS`.
A client must send the token to a loopback address only.

A read sends no model request and does not use a forwarding slot. It can wait up to 3 seconds for a [Synthetic](#synthetic) poll.

## Reply

```json
{
  "version": 1,
  "generated_at": "2026-12-27T12:00:00Z",
  "accounts": [
    {
      "account": "codex-work",
      "provider": "codex",
      "models": ["gpt-work"],
      "status": "ok",
      "source": "header",
      "observed_at": "2026-12-27T11:59:30Z",
      "windows": [
        {
          "name": "primary",
          "window_seconds": 18000,
          "used_percent": 100,
          "resets_at": "2026-12-27T15:00:00Z"
        }
      ]
    },
    {
      "account": "codex-spare",
      "provider": "codex",
      "models": ["gpt-spare"],
      "status": "unknown",
      "reason": "no_reading",
      "windows": []
    }
  ]
}
```

The [contract example](../internal/relay/testdata/quota-v1.json) has a normal reading, a reading from a 429 reply, an unknown account and a regenerating budget. A test compares it with the endpoint byte for byte.

| Field          | Meaning                                                                                    |
| -------------- | ------------------------------------------------------------------------------------------ |
| `version`      | Contract version. A client must ignore a reply with a version that it does not know        |
| `generated_at` | Time of this reply                                                                         |
| `account`      | Upstream label from the configuration                                                      |
| `provider`     | `codex` or `synthetic`                                                                     |
| `models`       | Model IDs that use this account, as the client sends them. Each ID is in one account only  |
| `status`       | `ok`: `windows` has at least one entry. `unknown`: `windows` is empty and `reason` is set  |
| `source`       | `header`: from a reply to a model request. `poll`: from a quota request. Only with `ok`     |
| `observed_at`  | Time when the proxy received the reading. Only with `ok`                                   |
| `windows`      | One entry for each limit. The highest `used_percent` shows the nearest limit               |

| Window field     | Meaning                                                                                      |
| ---------------- | -------------------------------------------------------------------------------------------- |
| `name`           | `primary` or `secondary` for Codex, `weekly` for Synthetic                                    |
| `window_seconds` | Length of the window. Absent if the provider does not send it                                 |
| `used_percent`   | Used share, from 0 to 100. Always present                                                     |
| `resets_at`      | Time when the window resets. Absent if the provider does not send it                          |
| `next_regen_at`  | Time of the next partial gain of a regenerating budget. It is not a reset. It can be in the past |
| `regen_percent`  | Size of that gain, in percent of the budget                                                   |

Do not use `name` to find the length of a Codex window. On some plans `primary` is the weekly window and there is no `secondary`.

Only accounts with a plan meter are in the list: `codex_oauth` and `chatgpt_plan` upstreams, and Synthetic.
If there are none, `accounts` is empty.
The reply has no token, key, balance, request count, plan name or provider account ID.

## Unknown and old readings

An unknown account is not an unused account. The reply never shows 0 for a value that the proxy does not have.

| `reason`      | Meaning                                                             |
| ------------- | ------------------------------------------------------------------- |
| `no_reading`  | The provider has sent no usable value for the current sign-in since this proxy started |
| `expired`     | Each known window passed its `resets_at`                            |
| `unavailable` | The Synthetic poll failed and there is no earlier reading           |

The proxy removes a window when its `resets_at` passes. It does not remove a reading because of age: use `observed_at` and select a limit.

Readings are in memory, for one proxy process. They are lost when the process stops and on a [fixed endpoint restart](configuration.md#fixed-managed-endpoint-and-planned-restart).

## Codex

The proxy reads `x-codex-primary-*` and `x-codex-secondary-*` (`used-percent`, `window-minutes`, `reset-at`) from each reply, also from errors such as 429.
A reply without these headers does not change the reading.
If you sign in with a different ChatGPT account ID in the same Codex or Pi store, the proxy removes the reading of the old account.
Use of the account by the Codex CLI, or through a different proxy, is not visible until the next reply through this proxy.
Other `x-codex-<limit>-*` headers are for limits that the proxy cannot match to a model ID. It ignores them.
`chatgpt_plan` uses a different endpoint. If that endpoint does not send the headers, the account stays `no_reading`. If you register a different account in the same directory, restart the proxy.

## Synthetic

The proxy finds a Synthetic account by the host `api.synthetic.new` in `messages_url`. See the [example](../examples/synthetic.json).
When a client reads the endpoint, the proxy sends `GET https://api.synthetic.new/v2/quotas` with the key of that upstream.
It sends at most one poll per minute for each upstream, also after a failure. If no client reads the endpoint, there are no polls.
[Synthetic documents](https://dev.synthetic.new/docs/synthetic/quotas) that these requests do not count against the plan limits.

`used_percent` is 100 minus `planWeeklyLimit.percentRemaining`. The public documentation of Synthetic does not describe this field.
If its shape changes, the poll fails.
After a failed poll, an earlier reading stays with its old `observed_at`. The log has one `quota poll failed` warning until a poll succeeds.

## Older proxies

A proxy before v0.10.0 answers this path with a local 404, and with 401 if the token is missing. It does not send the request to a provider.
Accept only a 200 reply with a known `version`. Treat all other results as no data.
