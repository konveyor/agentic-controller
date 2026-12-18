# Phase: Messaging

Convert MDB (Message-Driven Bean) classes to SmallRye Reactive Messaging. Replace JMS producers with Emitter.

## Steps

1. Read `references/pattern-map.md`
2. Identify all MDB classes (`@MessageDriven` / `implements MessageListener`)
3. Identify all JMS producer classes (`JMSContext`, `MessageProducer`)

### MDB → @Incoming

```java
// Before
import javax.ejb.MessageDriven;
import javax.ejb.ActivationConfigProperty;
import javax.jms.Message;
import javax.jms.MessageListener;
import javax.jms.TextMessage;

@MessageDriven(activationConfig = {
    @ActivationConfigProperty(propertyName = "destinationType",
                              propertyValue = "javax.jms.Queue"),
    @ActivationConfigProperty(propertyName = "destination",
                              propertyValue = "java:/queues/orders")
})
public class OrderServiceMDB implements MessageListener {
    public void onMessage(Message msg) {
        String body = ((TextMessage) msg).getText();
        // process body...
    }
}

// After
import jakarta.enterprise.context.ApplicationScoped;
import org.eclipse.microprofile.reactive.messaging.Incoming;

@ApplicationScoped
public class OrderServiceMDB {
    @Incoming("orders")
    public void onMessage(String body) {
        // same processing logic — body arrives as String directly
    }
}
```

Add to `application.properties`:
```properties
mp.messaging.incoming.orders.connector=smallrye-amqp
mp.messaging.incoming.orders.address=orders
%dev.mp.messaging.incoming.orders.connector=smallrye-in-memory
```

Derive the channel name from the queue/topic name in the original `@ActivationConfigProperty`.

### A listener that subscribes itself → @Incoming

A class can `implements MessageListener` with no `@MessageDriven`: its own code looks up a connection
factory and a destination through JNDI and calls `setMessageListener(this)`. Nothing else calls it, but
it is a message consumer, not dead code (see "Keep code the framework calls" in `SKILL.md`). Convert it
like an MDB: keep the `onMessage` logic, and drop the JNDI and connection code.

```java
// Before
public class InventoryNotifier implements MessageListener {
    @Inject CatalogService catalog;
    public void init() throws NamingException, JMSException {
        TopicConnectionFactory f = (TopicConnectionFactory) ctx.lookup("TCF");
        Topic topic = (Topic) ctx.lookup("topic/orders");
        // ... createTopicConnection(), createSubscriber(topic) ...
        subscriber.setMessageListener(this);
    }
    public void onMessage(Message msg) { /* check stock, warn the supplier */ }
}

// After
@ApplicationScoped
public class InventoryNotifier {
    @Inject CatalogService catalog;
    @Incoming("orders")
    public void onMessage(String body) { /* same logic */ }
}
```

The channel name comes from the destination it looked up (`topic/orders` → `orders`). If another
consumer already reads that channel, give this one its own channel on the same address.

### JMS Producer → @Outgoing / Emitter

```java
// Before
@Resource(mappedName = "java:/topic/orders")
private Topic ordersTopic;
@Inject JMSContext context;

public void send(String payload) {
    context.createProducer().send(ordersTopic, payload);
}

// After
import org.eclipse.microprofile.reactive.messaging.Channel;
import org.eclipse.microprofile.reactive.messaging.Emitter;

@Inject @Channel("orders-out") Emitter<String> emitter;

public void send(String payload) {
    emitter.send(payload);
}
```

Add to `application.properties`:
```properties
mp.messaging.outgoing.orders-out.connector=smallrye-amqp
mp.messaging.outgoing.orders-out.address=orders
%dev.mp.messaging.outgoing.orders-out.connector=smallrye-in-memory
```

### Import removals

Remove all JMS imports — they have no direct replacement:
```
javax.jms.*              → REMOVE
```

4. Run the build gate

## Build gate

Before you commit, run `/opt/skills/javaee-to-quarkus/scripts/check-compile` (see the build gate in `SKILL.md`): there must be no errors in the files this phase changed. Errors in classes that later phases migrate are expected; leave them.

Common issues in this phase's files:
- Missing `quarkus-smallrye-reactive-messaging-amqp` extension in pom.xml
- `cannot find symbol @Incoming` — add the extension
- `cannot find symbol Emitter` — add `@Channel` import from `org.eclipse.microprofile.reactive.messaging`
