# Messaging RabbitMQ

Runtime RabbitMQ para publicar y consumir mensajes JSON con soporte opcional de DLQ, retries,
declaración idempotente de carriles (`EnsureLanes`) y reparación automática de canal cerrado al publicar.

## Alcance

- Modulo Go: `github.com/EduGoGroup/edugo-shared/messaging/rabbit`
- Carpeta: `messaging/rabbit`
- Fase documental actual: `fase 1`, solo con evidencia local del repositorio

## Instalacion

```bash
go get github.com/EduGoGroup/edugo-shared/messaging/rabbit
```

El modulo se puede versionar y consumir de forma independiente gracias a su `go.mod` propio.

## Procesos documentados

1. Conectar a RabbitMQ y abrir un canal reutilizable (`Connect` o `ConnectWithReconnect`).
2. Declarar exchanges, queues, bindings y QoS/prefetch segun configuracion.
3. Declarar y recordar la lista compartida de carriles con `EduGoLanes()` y `Connection.EnsureLanes(lanes)`:
   - Cada carril se declara en un canal temporal (exchange `topic` duradero, cola duradera con
     `x-max-priority: 10`, `x-dead-letter-exchange` y `x-dead-letter-routing-key`, y su binding), para
     que un rechazo del broker no cierre el canal de publicación ni bloquee los demás carriles.
   - No crea la DLX ni las colas `.dlq` (las sigue creando el consumidor al arrancar).
   - Al reconectar (`ConnectWithReconnect`), vuelve a declarar la lista sobre la conexión nueva antes de
     ponerla en uso; si alguna declaración falla, la anota en el logger y usa la conexión igualmente.
4. Publicar mensajes serializados a JSON con prioridad y contexto (`Publish`, `PublishWithPriority`).
5. Reparación automática de canal cerrado al publicar (solo en conexiones con `ReconnectConfig.Enabled`):
   - Si el envío falla con `amqp.ErrClosed` mientras la conexión sigue abierta y el `ctx` sigue vigente,
     redeclara la lista recordada, reabre el canal de publicación, comprueba en un canal temporal que el
     exchange destino exista (salvo el exchange por defecto `""`) y realiza **un único reintento** sin
     espera.
   - Varias publicaciones concurrentes sobre el mismo canal cerrado se serializan y reparan una sola vez.
   - Anota por el logger de la conexión la reapertura (`canal RabbitMQ reabierto`) y los fallos con
     exchange, clave y causa, sin registrar nunca el cuerpo del mensaje ni la dirección del broker.
6. Consumir mensajes, ejecutar handlers y hacer ack o nack segun resultado.
7. Reintentar con backoff o mandar a la cola muerta: el mensaje muerto es persistente y lleva el error
   (`x-error`) y el motivo (`x-dead-reason`); un error permanente (`ConsumerConfig.IsPermanent`) muere
   sin reintentos. Detalle en la documentacion del modulo.

## Qué NO cubre la reparación del canal

- **El mensaje que provoca el cierre del canal ni los enviados antes de recibir el aviso del broker:**
  devuelven `nil` porque `PublishWithContext` opera sin confirmaciones del servidor (`publisher confirms`),
  y nunca se reenvían.
- **Una cola borrada mientras su exchange sigue vivo:** el broker no cierra el canal al publicar, así que
  no dispara reparación; la cola se recrea al reconectar o al reiniciar el servicio.
- **Un servidor RabbitMQ caído al arrancar el servicio:** la reconexión solo vigila conexiones ya
  establecidas.
- **Canales de consumidores ni conexiones creadas con `Connect` (sin reconexión habilitada):** la
  reparación al publicar no actúa sobre ellos.

## Navegacion

- [Documentacion del modulo](docs/README.md)
- [Changelog](CHANGELOG.md)

## Operacion local

- `make build`
- `make test`
- `make check`
- Revisar `docs/README.md` para notas especificas de tests e integracion

## Notas actuales

- El modulo cubre happy path, reintentos, DLQ, declaración compartida de carriles y reparación de canal.
- La salud de la conexion se valida mediante un exchange temporal para evitar race conditions.
- Tiene tests unitarios e integracion bastante amplios.
