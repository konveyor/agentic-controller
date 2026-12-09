# Phase: Build Config

Restructure pom.xml for Quarkus: change packaging, add Quarkus BOM and plugin, replace Java EE dependencies with Quarkus extensions.

## Steps

1. Read `references/dependency-map.md`
2. Open `pom.xml`

### Packaging

```xml
<!-- Before -->
<packaging>war</packaging>

<!-- After -->
<packaging>jar</packaging>
```

### Remove Java EE umbrella dependency

```xml
<!-- Remove -->
<dependency>
    <groupId>javax</groupId>
    <artifactId>javaee-api</artifactId>
</dependency>
```

Also remove `maven-war-plugin` from `<build><plugins>`.

### Add Quarkus BOM

Use one Quarkus version for the BOM and for the plugin below. Unless the run names a version, use 3.8.4: this skill's extension names, `references/dependency-map.md` and the API rules in later phases are written against it. With 3.9 or later, use the renamed REST extensions that `references/dependency-map.md` lists. Do not change the version to get past a build error.

```xml
<dependencyManagement>
    <dependencies>
        <dependency>
            <groupId>io.quarkus.platform</groupId>
            <artifactId>quarkus-bom</artifactId>
            <version>3.8.4</version>
            <type>pom</type>
            <scope>import</scope>
        </dependency>
    </dependencies>
</dependencyManagement>
```

### Add Quarkus Maven plugin

```xml
<build>
    <plugins>
        <plugin>
            <groupId>io.quarkus.platform</groupId>
            <artifactId>quarkus-maven-plugin</artifactId>
            <version>3.8.4</version>
            <extensions>true</extensions>
            <executions>
                <execution>
                    <goals>
                        <goal>build</goal>
                        <goal>generate-code</goal>
                        <goal>generate-code-tests</goal>
                    </goals>
                </execution>
            </executions>
        </plugin>
    </plugins>
</build>
```

### Add Quarkus extensions

Pick extensions based on what the app actually uses. See `references/dependency-map.md` for the full mapping.

Key examples:

| App uses | Quarkus extension |
|---|---|
| CDI / EJB | `quarkus-arc` (always include) |
| JAX-RS + JSON | `quarkus-resteasy-reactive-jackson` |
| JPA / Hibernate | `quarkus-hibernate-orm` |
| PostgreSQL | `quarkus-jdbc-postgresql` |
| H2 (dev/test) | `quarkus-jdbc-h2` |
| DB migrations | `quarkus-flyway` |
| JMS / MDB | `quarkus-smallrye-reactive-messaging-amqp` |
| Health checks | `quarkus-smallrye-health` |
| OAuth2 / Keycloak | `quarkus-oidc` |
| Swagger UI | `quarkus-smallrye-openapi` |

Do NOT add extensions speculatively — only add what the source code needs.

### Remove the libraries the extensions replace

When an extension replaces a library the app declared, remove that library's dependency. If another dependency still needs the library, keep it but delete its `<version>`, so the BOM picks a version that works with Quarkus. An old explicit version overrides the BOM and breaks the Quarkus build even when the code compiles.

```xml
<!-- Before -->
<dependency>
    <groupId>org.flywaydb</groupId>
    <artifactId>flyway-core</artifactId>
    <version>4.1.2</version>
</dependency>

<!-- After: quarkus-flyway brings flyway-core at the version Quarkus needs -->
<dependency>
    <groupId>io.quarkus</groupId>
    <artifactId>quarkus-flyway</artifactId>
</dependency>
```

The same goes for Hibernate, RESTEasy, Jackson, SmallRye and any other library `references/dependency-map.md` maps to an extension.

3. Run the build gate

## Build gate

Before you commit, run `/opt/skills/javaee-to-quarkus/scripts/check-compile` (see the build gate in `SKILL.md`). This phase passes when every dependency resolves. The Java sources still use Java EE APIs, so they will not compile until later phases migrate them: that is expected, and not this phase's to fix. Do not add Java EE API dependencies back to make them compile.

Common issues:
- Missing Quarkus extensions for dependencies the app uses
- An artifact or version that does not exist (check-compile lists it as unresolved): use the one in `references/dependency-map.md`
- Version conflicts between old Java EE JARs and Quarkus-managed dependencies: remove the old JAR, or its `<version>` (see above)
- The Quarkus plugin fails to load (`No implementation for ... was bound`, `A required class was missing while executing io.quarkus...`): the pom's Quarkus version or an old pinned library is wrong, not the Maven install. Check the BOM and plugin use the same version (3.8.4 unless the run named another) and no replaced library keeps an explicit version
- `maven-war-plugin` left in pom.xml after packaging change
