---
name: javaee-to-quarkus
description: Migrates Java EE 7/8 applications (WebLogic, JBoss, WildFly) to Quarkus 3.
  Use when moving off a traditional Java EE application server to the Quarkus runtime,
  not just renaming javax to jakarta.
license: Apache-2.0
metadata:
  source: java-ee-7
  target: quarkus-3
  language: java
  build_tool: "maven: mvn compile"
  guide_url: https://quarkus.io/guides/migration-guide
  generated_by: migration-skills-generator
  generated_at: 2026-07-20
---

# Java EE 7/8 to Quarkus 3 Migration

**Prerequisite:** Ensure your application compiles on Java EE before starting. Java 17 is the minimum JDK for Quarkus 3.

This migration goes beyond a javax-to-jakarta namespace rename. It replaces the Java EE programming model with Quarkus: EJB → CDI managed beans, JMS/MDB → SmallRye Reactive Messaging, WAR → JAR packaging, persistence.xml → application.properties, JNDI lookups → direct injection, and app server lifecycle hooks → Quarkus lifecycle events. The result is a standalone Quarkus application with no application server dependency.

## Phases

Execute in order. After each phase, run that phase's build gate (see [Build gate](#build-gate)).

1. **Build Config** — Restructure pom.xml: WAR→JAR, add Quarkus BOM and plugin, replace Java EE dependencies with Quarkus extensions. See `modules/build-config.md`.
2. **App Config** — Replace persistence.xml with application.properties, remove web.xml and beans.xml. See `modules/app-config.md`.
3. **EJB to CDI** — Replace EJB annotations with CDI, remove Remote/Local interfaces, replace JNDI lookups with injection. See `modules/ejb-to-cdi.md`.
4. **Messaging** — Convert MDB classes to SmallRye Reactive Messaging, replace JMS producers with Emitter. See `modules/messaging.md`.
5. **Lifecycle** — Replace server-specific lifecycle listeners with Quarkus startup/shutdown events. See `modules/lifecycle.md`.
6. **Cleanup** — Delete legacy files, remove weblogic/jboss stubs, verify no javax.* EE imports remain. See `modules/cleanup.md`.

## Decisions before planning

Some choices this migration forces are not in the code: the production database, the messaging broker, what happens to a server-rendered view layer, how users authenticate, who calls a remote EJB. `references/decisions.md` lists them, with the evidence that settles each without asking, the options, and a default recommendation. Read it before planning, or when asking a human about the application.

## How to use

Load each phase's module when starting that phase. Each module contains before/after code examples and references mapping tables in `references/`. Apply every applicable transformation to the codebase.

## Keep code the framework calls

A class that no Java code calls is often still live, because the server calls it: message listeners, servlet filters and listeners, scheduled jobs and timers, startup and shutdown hooks, JAX-RS providers, CDI observers. The server finds them by an annotation, by a deployment descriptor (`web.xml`, `ejb-jar.xml`, `weblogic-*.xml`), or by registration code in the class itself, such as `setMessageListener(this)`.

Before a plan step or a phase deletes one of these as unused, name the evidence that nothing activates it. "No Java callers" and "no annotation" are not evidence. Check three places and stop: its annotations, the deployment descriptors, and its own registration code. Do not search the whole repository.

If you find no such evidence, do not delete it: migrate the trigger with the logic (a JMS listener becomes an `@Incoming` method on the same destination, see `modules/messaging.md`) and say in the plan, or in the commit message, that its activation is unconfirmed.

## Build gate

The phases migrate the application in stages, so between phases the project is meant to be partly broken. Once Build Config replaces the Java EE dependencies, every class still using `javax.ejb`, `javax.jms` and the like stops compiling until its own phase migrates it. A full `mvn compile` therefore fails after every phase except the last, and most of those errors are not the current phase's to fix.

After each phase, and before you commit it, run `/opt/skills/javaee-to-quarkus/scripts/check-compile` from the project root. That is where the agentic controller installs this skill; elsewhere, run `scripts/check-compile` from this skill's directory on disk. Some runtimes show skill files to their file tools under a virtual path such as `/skills/...`, which the shell cannot run. The script builds the project and reports only what the current phase owns:

- compile errors in files changed since the last commit, and errors anywhere that name a class deleted since then (deleting a class breaks its callers, and fixing them is the deleting phase's job)
- dependencies Maven cannot resolve (that artifact or version does not exist: use the one `references/dependency-map.md` names, do not guess another)
- otherwise `NOTHING TO FIX IN YOUR CHANGES`: commit the phase, even though other files still fail

| Phase | The gate passes when |
|---|---|
| Build Config | every dependency resolves; compile errors in Java sources are expected |
| App Config, EJB to CDI, Messaging, Lifecycle | there are no errors in the files the phase changed, or naming a class it deleted |
| Cleanup | the whole build passes: `check-compile --all` reports nothing |

If the code compiles but `mvn package` fails inside the Quarkus plugin (`No implementation for ... was bound`, `A required class was missing while executing io.quarkus...`), the Maven install is fine: the pom is wrong. The Quarkus BOM and plugin must use the same version (3.8.4 unless the run names another), and a library an extension replaces must not keep its own `<version>` (see `modules/build-config.md`). Fix the pom; do not inspect the Maven cache or download plugin jars.

Never make an earlier phase's leftovers compile by stubbing or commenting code out, or by adding Java EE API dependencies back: `javaee-api`, `jakarta.jakartaee-api`, `jboss-*-api_*_spec`, or single-spec jars such as `jakarta.jms-api`, `jakarta.xml.bind-api` and `jakarta.activation-api`. Either undoes the migration. When code needs one of those APIs, add the Quarkus extension that `references/dependency-map.md` names for it. If the gate still fails on your own changes and you cannot fix them, stop and report to the user.

Without the script, approximate it: `mvn -q validate dependency:resolve` must pass after every phase, and judge `mvn compile` errors only in the files the phase changed.

## Use only APIs that exist

Every package, class and method you write must exist in the JDK or in a dependency of the project. Models often invent a plausible rename, so check before you write one:

- A `javax` package becomes `jakarta` only where a table in this skill says so. Java SE packages keep `javax`: `javax.sql`, `javax.naming`, `javax.crypto`, `javax.net`, `javax.security.auth`, `javax.security.cert`, `javax.transaction.xa`, `javax.xml.parsers`, `javax.xml.transform`, `javax.annotation.processing`. There is no `jakarta.sql`, `jakarta.naming` or `jakarta.crypto`.
- Quarkus has no EJB. There is no `jakarta.ejb`: replace each EJB annotation as `references/annotation-map.md` says, or remove it.
- Quarkus has no JMS API here. Use SmallRye Reactive Messaging as `references/pattern-map.md` says, not `jakarta.jms`.

Before you import a class or call a method that neither this skill nor the project's own code shows you, look it up with `/opt/skills/javaee-to-quarkus/scripts/find-class` (in the agent pod; elsewhere `scripts/find-class` in this skill's directory), run from the project root:

| Command | Answers |
|---|---|
| `find-class DataSource` | which classes of that name exist, best match first: `javax.sql.DataSource (jdk)` |
| `find-class jakarta.sql` | whether a package exists, and the real packages named like it |
| `find-class -m org.jboss.logging.Logger` | a class's public methods and their parameters |

`check-compile` adds a `->` line under each error about a package, class or method that does not exist, saying where it really is or what the class does have. Use that name; do not try another guess.

