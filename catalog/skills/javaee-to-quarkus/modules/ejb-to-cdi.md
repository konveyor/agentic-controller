# Phase: EJB to CDI

Replace EJB annotations with CDI managed beans. Remove Remote/Local interfaces and JNDI lookups.

## Steps

1. Read `references/annotation-map.md`
2. Process all Java source files

### Annotation replacements

Apply to every EJB class:

| Before | After |
|---|---|
| `@Stateless` | `@ApplicationScoped` |
| `@Stateful` | `@ApplicationScoped` |
| `@Singleton` (javax.ejb) | `@ApplicationScoped` (jakarta.enterprise) |
| `@EJB` | `@Inject` |
| `@Local` | REMOVE |
| `@Remote` | REMOVE |
| `@LocalBean` | REMOVE |
| `@TransactionAttribute` | `@Transactional` (jakarta.transaction) |

### Import replacements

```
javax.ejb.*              → REMOVE (handled via annotation changes above; there is no jakarta.ejb)
javax.inject.*           → jakarta.inject.*
javax.enterprise.*       → jakarta.enterprise.*
javax.persistence.*      → jakarta.persistence.*
javax.ws.rs.*            → jakarta.ws.rs.*
javax.transaction.*      → jakarta.transaction.*
javax.json.*             → jakarta.json.*
javax.xml.bind.*         → jakarta.xml.bind.*
javax.validation.*       → jakarta.validation.*
javax.annotation.*       → jakarta.annotation.*

Java SE packages keep their names (there is no jakarta.sql or jakarta.naming):
javax.sql.*  javax.naming.*  javax.crypto.*  javax.net.*  javax.security.auth.*  javax.security.cert.*
javax.transaction.xa.*  javax.xml.parsers.*  javax.xml.transform.*  javax.annotation.processing.*
```

Check any other class with `find-class` before you import it (see "Use only APIs that exist" in `SKILL.md`).

### Example: EJB service → CDI bean

```java
// Before
import javax.ejb.Stateless;
import javax.ejb.EJB;

@Stateless
public class OrderService {
    @EJB
    private InventoryService inventory;
}

// After
import jakarta.enterprise.context.ApplicationScoped;
import jakarta.inject.Inject;

@ApplicationScoped
public class OrderService {
    @Inject
    private InventoryService inventory;
}
```

### Remove Remote interfaces

Delete any `@Remote` interface files. Update classes that implemented them to remove the `implements` clause.

### Replace JNDI lookups with injection

```java
// Before
Hashtable<String, String> env = new Hashtable<>();
env.put(Context.INITIAL_CONTEXT_FACTORY, "org.wildfly.naming.client...");
Context ctx = new InitialContext(env);
FooService foo = (FooService) ctx.lookup("ejb:/ROOT/FooService!...");

// After
@Inject
FooService foo;
```

Remove all `Hashtable`, `InitialContext`, `Context.lookup`, JNDI imports.

3. Run the build gate

## Build gate

Before you commit, run `/opt/skills/javaee-to-quarkus/scripts/check-compile` (see the build gate in `SKILL.md`): there must be no errors in the files this phase changed, or naming a Remote or Local interface it deleted. Errors in classes that later phases migrate are expected; leave them. Message-driven beans are migrated in the Messaging phase.

Common issues in this phase's files:
- Missing `quarkus-arc` extension in pom.xml
- Dangling references to deleted Remote interfaces: the callers are usually in files this phase did not otherwise touch, and `check-compile` lists them as yours. Point each one at the bean class.
- JNDI lookup code still present
