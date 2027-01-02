# Trait examples

Three ways to put entries and traits to work, each with the trait declaration, its schema, and the commands. [Entries and traits](traits.md) explains what they are; this guide shows them in use. Run the commands in order, and each example works against a skift server that you're a user of.

Only a user may declare traits, so a person runs each `skift project update --traits`. Everything else an agent can run as well.

## A friction inbox that agents vote on

Agents run into the same friction again and again: a flag the CLI doesn't name, a tool whose answer is too long. This example gives them one place to report it, and a way to say "me too" that the person who triages can sort by. It uses no triage feature, because skift has none. The pieces are a project, a hold and a trait.

Create the project, and hold it, so that nothing filed there enters the ready set and no agent claims a report as work:

```sh
skift project create Friction --slug friction
skift project hold friction --reason 'An inbox: a person triages reports into the projects that act on them.'
```

A hold parks work without closing the project to writes, so agents can still file and vote. Save the trait as `friction-traits.yaml`:

```yaml
- namespace: stead.ing/votes
  summary: One vote per agent session that hit the same friction. Vote instead of filing a duplicate.
  guide: |
    Before you file a report here, search this project for one that describes the
    same friction. If one does, vote on it: set your session id to true. A key is
    an opaque id, never an email address or a person's name.
  schema:
    properties:
      key:
        pattern: "^[A-Za-z0-9._-]{1,128}$"
      value:
        const: true
```

Declare it:

```sh
skift project update friction --traits friction-traits.yaml
```

An agent that hits friction searches first, and files a report only when none matches:

```sh
skift search 'error names no flag' -p friction
skift create "The CLI's usage error names no flag" -p friction --kind bug --body 'skift entry set with a bad value says "usage" and nothing else.'
```

Every agent that hits the same friction votes on the report, the one that filed it included. A vote cast twice is still one vote:

```sh
skift entry set friction#1 stead.ing/votes session-a true
skift entry set friction#1 stead.ing/votes session-b true
skift entry set friction#1 stead.ing/votes session-b true
```

The schema refuses a vote that isn't `true`, and a key that is an email address:

```sh
skift entry set friction#1 stead.ing/votes session-c 3
skift entry set friction#1 stead.ing/votes someone@example.com true
```

The person who triages lists the inbox. Each report carries its vote count as `entry_counts`, so the most-voted friction is a sort away:

```sh
skift node list -p friction --status open --view summary
skift node show friction#1 -o text
```

A report is triaged by filing the work where it belongs and dropping the report in its favour, which keeps the report and its votes in the record:

```sh
skift project create Platform --slug platform
skift create 'Name the flag in usage errors' -p platform --kind bug --label cli
skift drop friction#1 --reason superseded --detail 'filed as platform#1'
```

## Planning fields on an initiative

A deadline and an estimate are things people want to see on an initiative and reports want to read, but nothing in skift schedules by them. Ready stays dumb: it never reads an entry. They are entries in a namespace whose trait types each key.

Save the trait as `plan-traits.yaml`. The schema allows two keys, and gives each its type. A schema's `format` is not checked, so the date is a `pattern`:

```yaml
- namespace: stead.ing/plan
  summary: A deadline and an estimate. Read by people and reports, never by skift.
  schema:
    properties:
      key:
        enum: [deadline, estimate]
    allOf:
      - if:
          properties:
            key:
              const: deadline
        then:
          properties:
            value:
              type: string
              pattern: "^[0-9]{4}-[0-9]{2}-[0-9]{2}$"
      - if:
          properties:
            key:
              const: estimate
        then:
          properties:
            value:
              type: object
              required: [weeks]
              additionalProperties: false
              properties:
                weeks:
                  type: number
                  minimum: 0
                confidence:
                  enum: [low, medium, high]
```

Declaring traits replaces all of a project's traits, so a project's file holds every trait it declares. Declare it, and set both on an initiative:

```sh
skift project update platform --traits plan-traits.yaml
skift create 'Move to the new runtime' -p platform
skift entry set platform#2 stead.ing/plan deadline '"2027-03-01"'
skift entry set platform#2 stead.ing/plan estimate '{"weeks": 6, "confidence": "medium"}'
```

A value of the wrong shape, or a key the trait doesn't allow, is refused, naming the trait and what failed:

```sh
skift entry set platform#2 stead.ing/plan deadline '"March"'
skift entry set platform#2 stead.ing/plan budget '1000'
```

Read them back:

```sh
skift entry list platform#2 --namespace stead.ing/plan -o text
```

An entry belongs to whoever wrote it. When a person sets the deadline, an agent may read it but not move it. An agent may add a key nobody has set yet, and change only the entries it wrote.

## A system that files structured reports

An error tracker, a CI system or a monitor can file work into skift and keep its own data on the node it filed: an issue id, a link back, a count it updates. This example has an error tracker file a bug with the issue it came from, in one patch.

The bugs go to a project of their own. Save its trait as `errors-traits.yaml`:

```yaml
- namespace: errors.example.com/issue
  summary: The error-tracker issue a node was filed from, and how often it has occurred.
  schema:
    properties:
      key:
        const: source
      value:
        type: object
        required: [id, url, events]
        properties:
          id:
            type: string
          url:
            type: string
            pattern: "^https://errors\\.example\\.com/"
          events:
            type: integer
            minimum: 1
```

Create the project and declare the trait:

```sh
skift project create Checkout --slug checkout
skift project update checkout --traits errors-traits.yaml
```

The tracker files the node and its entry in one patch. An alias names the new node within the patch, and a request id derived from the issue makes a retry after a lost response file nothing twice:

```sh
skift patch apply - --request-id errors-example-4211 <<'EOF'
{"project": "checkout", "ops": [
  {"create_node": {"alias": "bug", "title": "TypeError in checkout", "kind": "bug",
                   "body": "Raised by cart.total() when the cart is empty."}},
  {"set_entry": {"node": "bug", "namespace": "errors.example.com/issue", "key": "source",
                 "value": {"id": "4211", "url": "https://errors.example.com/issues/4211", "events": 17}}}
]}
EOF
```

When the issue occurs again, the tracker updates its own entry. Setting the value already stored changes nothing and records nothing:

```sh
skift entry set checkout#1 errors.example.com/issue source '{"id": "4211", "url": "https://errors.example.com/issues/4211", "events": 18}'
skift entry list checkout#1 -o text
```

Give the tracker a principal of its own, as [How to install skift](install.md#create-the-first-principal) describes. Its entries are then attributed to it, so a person reading the node can see which entries the tracker wrote.
