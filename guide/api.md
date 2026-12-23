# API

Other programs can use Vedetta too. A program starts a research, goes away, and comes back
for the answer, with Vedetta's checks as data: the pages read and their dates, the links, the
numbers and names not found.

The addresses start with `/api/v1/`. Within version 1 fields can be added. None is removed,
and none changes meaning. Other addresses under `/api/` belong to Vedetta's page and can
change.

## Access

The API has the same access as the page. Without an access code, whoever reaches Vedetta can
use it. With a code, send it with each request:

```
Authorization: Bearer <code>
```

or `X-Vedetta-Token: <code>`. If a program on another machine uses Vedetta, set an access
code (see [Security](security.md)). From a browser, other sites cannot call Vedetta unless
you list them (`VEDETTA_CORS_ORIGINS`).

## Start a research

```
POST /api/v1/research
Content-Type: application/json

{ "question": "Who was Philipp Emanuel Weidmann?", "language": "en" }
```

- `question` is required.
- `language` is the language of the answer and of the notes: `it`, `en`, `de`, `fr` or `es`.
  Leave it out and Vedetta reads it from the question. A very short question ("Who is X?") may
  not show its language, and then it is English. A program that knows the language should
  send it.
- `follow_up_of` is the `id` of a research, to ask a follow-up in the same conversation.
  The `id` stays the same and `turn` grows.

The model, the search service and the page reader are the ones chosen in Settings. A field
this version does not know is refused with 400. It is never silently ignored.

The answer comes at once:

```
202 Accepted
Location: /api/v1/research/9aa18e52-…?request_id=5c0e7d41-…

{ "id": "9aa18e52-…", "request_id": "5c0e7d41-…", "turn": 1, "status": "running" }
```

- `id` is the conversation: a follow-up keeps it.
- `request_id` is this request, and only this one: it never changes. Read the result with it.
- `turn` is the place of this question in the conversation, counting from 1.

`status` is `queued` when other researches are ahead, and then `queue_position` says where
this one is.

| Code | `error.code` | When |
|---|---|---|
| 400 | `invalid_request`, `question_required`, `language_unsupported` | the request is not right |
| 401 | `access_code_required` | an access code is set and was not sent |
| 404 | `not_found` | `follow_up_of` names no research |
| 409 | `busy` | a research is running or waiting in that conversation, from the API or from the page |
| 429 | `queue_full` | 10 researches are waiting already; `Retry-After` says when to try again |
| 503 | `model_unreachable` | the model did not give its list of models within 5 seconds: nothing was started |

Errors always have the same shape:

```json
{ "error": { "code": "model_unreachable", "message": "the model does not answer: …" } }
```

## One at a time

The API's researches run one at a time, in the order they came. There is one model, and two
researches at once slow each other down. Up to 10 can wait.

Searches started from the page never wait in this queue: they start at once, even while a
research of the API is running. Only in the same conversation they do not mix: while a
request of the API waits or runs in it, the page cannot ask there until it ends.

The queue is kept in memory. If Vedetta restarts, researches that were waiting or running
are lost: start them again.

## Read a research

```
GET /api/v1/research/{id}?request_id=5c0e7d41-…
GET /api/v1/research/{id}?turn=2
GET /api/v1/research/{id}
```

- With `request_id` you get that request, whatever else was asked in the conversation after
  it. If Vedetta no longer knows it, the answer is `404` with `request_unknown`: Vedetta was
  restarted before it was saved, or it ended more than 24 hours ago without a saved answer.
- With `turn` you get the question at that place in the conversation, and its `request_id`
  (empty for questions asked from the page or before December 2026).
- With neither you get what Vedetta knows of the conversation now: a request of the API
  waiting or running, otherwise the last question saved.

To follow a request, use `request_id`. A turn is a place, and in two cases it can go to
another question: when the archive could not save an answer, and when Vedetta restarted
during a research. Then that question leaves no row, and the next one takes the same number.

| `status` | What it means |
|---|---|
| `queued` | waiting; `queue_position` says where |
| `running` | at work; `progress` says the phase (`starting`, `searching`, `reading`, `writing`, `checking`), the searches made and the pages asked for (`reads`; some may not open) |
| `done` | finished: `result` has the answer. If the archive could not save it, `error.code` is `not_saved`: the answer is kept in memory for 24 hours, until Vedetta restarts |
| `stopped` | stopped on request; `result` has what was written, or is `null` |
| `failed` | finished without an answer; `error` says why |
| `interrupted` | asked and never answered, and nobody is working on it: Vedetta was restarted (only without `request_id`) |

There is no percentage. How much work is left is decided by the model as it works, so a
percentage would be invented. A research takes minutes, so reading the status every 15–30
seconds is enough.

A question that ends without an answer, failed or stopped, keeps its turn: the conversation
saves it with how it ended, and the page shows it too.

The other fields of a research: `request_id`, `turn`, `turns` (turns saved in the conversation),
`question`, `origin` (`api`, or `page` for a search started from the page), `created_at`,
`started_at`, `finished_at`.

### The result

| Field | What it holds |
|---|---|
| `answer` | the answer, in Markdown, without the notes |
| `notes` | Vedetta's notes in Markdown, as the page shows them: what was done, what to check, the pages read |
| `language`, `model` | the language the answer was asked in (the notes are in it), and the model that wrote it |
| `provenance` | `researched` (the answer cites pages the model read), `parametric` (it cites none: it rests on previews and on what the model knows), `partial`, `degraded` (the model failed at some step) |
| `partial` | the research was cut short (a stop, a limit): the answer may be incomplete |
| `pages_read` | the pages the model read, in order: `n` (its number in the notes), `url`, `title`, `published` and `modified` (the dates the page declares, as `YYYY-MM-DD`; absent when it declares none), `file_date` (the dates are a PDF file's, not always the document's), `partial` (only a part was read) and `partial_why` (why, in order: `download`, the page was larger than Vedetta downloads, or `extraction`, a PDF not read whole; then `room`, it did not fit in the conversation), `read_at`, `from_memory` (Vedetta's copy of the page, read earlier), `given_bytes` and `given_sha256` (how many bytes of the page's extracted text the model got, from the start, and their SHA-256, taken on that text before Vedetta wraps it for the model: a follow-up counts only that text, and only if Vedetta's copy still begins with it) |
| `pages_removed` | pages read and then taken out, because the conversation grew too long: the model wrote without them, so they are not in `pages_read` and their links are not `read` |
| `pages_unreadable` | pages the model asked for that did not open: `url`, `reason` |
| `links` | each link of the answer, once, with its `state` (below) |
| `checks` | the checks: `quotes` (`done`; `partial`, only some of the sentences were checked; or why there are no quotes), `sentences`, `sentences_quoted` and `sentences_unchecked` (the sentences of the answer to be quoted, those whose quote was found on a page read, and those Vedetta could not check), `numbers_checked`, `numbers_missing` (`sentence`, `numbers` found nowhere the model saw), `names_missing` (names added after the review and found nowhere: `sentence`, `names`, `near`, spellings close to each name seen in the sources), `sent_back` (sentences the review sent back to the model) |
| `search` | `queries`, `empty`, `engines_silent` (engines that did not answer), `fallback` (some searches went to the backup service) and `fallback_why` (`failed`: the main service did not answer; `empty`: it found nothing; `both`) |
| `details` | `not_saved` for an answer saved before December 2026: pages, links and language were not kept as data then |

The states of a link:

- `read`: the model read the page in this research, and had it when it wrote;
- `checked`: the model did not read it; Vedetta opened it, and it says what the sentences
  citing it say;
- `partial`: it says it only in part;
- `unread`: not read and not checked;
- `address`: the link only gives an address, such as a project's site, and cites nothing.

There is no verdict and no score. Vedetta gives what it checked, and the program decides how
much weight to give it.

## Stop, delete, follow

- `POST /api/v1/research/{id}/stop` stops a research. One that is running saves what it has
  (`202`, `"status": "stopping"`). One that is waiting leaves the queue (`200`,
  `"status": "stopped"`), and its turn is saved as stopped. `409 not_running` if it is over.
  A Stop that comes after the answer was saved changes nothing: the status says how the research
  ended.
- `DELETE /api/v1/research/{id}` deletes the conversation with all its turns, like Delete
  on the page. What Vedetta keeps in memory of its requests goes too, and a request still
  waiting never starts. Deleting from the page, or deleting every search in Settings, does
  the same. A question sent while a deletion is under way waits for it to end; a follow-up of
  the conversation deleted meanwhile gets `404 not_found`.
- `GET /api/v1/research/{id}/events?from=N` gives the events of a running research as the
  page gets them (Server-Sent Events). These events belong to the page and can change
  between versions. A program should rely on the status.

## On the page

The API's researches have a page of their own, **API searches**, under the Library in the
menu. It appears once there is one. They are not in Recent or in the Library, so a program
that asks often does not crowd them. You can find them, read them, continue them and delete
them from there, as in the Library, and what Vedetta keeps (see [Your data](your-data.md))
applies to them too. A research of the API continued from the page stays on that page.

## Examples

With `curl`:

```
curl -s -X POST http://localhost:3030/api/v1/research \
  -H 'Content-Type: application/json' \
  -d '{"question": "Who was Philipp Emanuel Weidmann?"}'

curl -s http://localhost:3030/api/v1/research/<id>
```

In Python, with the standard library only:

```python
import json, time, urllib.request

BASE = "http://localhost:3030/api/v1"
CODE = None  # the access code, if one is set

def call(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method,
                                 headers={"Content-Type": "application/json"})
    if CODE:
        req.add_header("Authorization", "Bearer " + CODE)
    with urllib.request.urlopen(req) as r:  # 4xx and 5xx raise HTTPError, with the error in its body
        return json.load(r)

start = call("POST", "/research", {"question": "Who was Philipp Emanuel Weidmann?"})
while True:
    time.sleep(15)
    r = call("GET", f"/research/{start['id']}?request_id={start['request_id']}")
    if r["status"] not in ("queued", "running"):
        break

if r["result"]:
    print(r["result"]["answer"])
    for p in r["result"]["pages_read"]:
        print(p["n"], p["url"], p.get("published", ""))
else:
    print(r["status"], r["error"])
```

## Both sides of a claim

Vedetta does not judge claims. To weigh one, start two researches, one looking for what
supports it and one for what contradicts it, and compare the two answers and their checks.
