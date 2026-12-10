# Migración de la API BCV a Go

## Estado en producción desde el 10 de diciembre de 2026

En `vps-deploy`, Nginx envía el tráfico a Go en `127.0.0.1:3007`. PM2 supervisa `cambio-api-go` y el servicio de arranque `pm2-deployuser` lo restaura al reiniciar el VPS. Node está apagado. Su compilación y su configuración se conservan para un arranque manual en el puerto 3006. La primera release Go corresponde a `58b6acf`.

El checkout es `~/apps/bcv-rates`. El lanzador `~/.local/bin/start-bcv-go` carga el entorno privado de Go desde `~/.config/bcv-rates/go.env` y el selector del scraper desde `~/.config/bcv-rates/ingest.env`. Luego ejecuta `releases/current/bcv-api`. El proceso Node lee el archivo `.env` de la raíz del checkout. Go tiene la ingesta activa y Node la tiene apagada. Al rotar credenciales, actualizar el entorno de los dos procesos.

Para las siguientes releases, actualizar el checkout por avance rápido, construir el binario para la arquitectura del VPS en un directorio por SHA, verificar su suma si se transfiere desde otra máquina y actualizar el enlace `releases/current` de forma atómica. Reiniciar `cambio-api-go` con PM2 y verificar tanto `/api/health` como las lecturas tRPC por el dominio público. La unidad systemd que aparece más abajo es una alternativa para instalaciones nuevas.

### Reversión en este VPS

1. Desde `~/apps/bcv-rates`, comprobar que `.env` contiene `BCV_INGEST_ENABLED=false` y arrancar Node con `pm2 start ecosystem.config.js --only cambio-api --env production`. Confirmar que `curl -fsS http://127.0.0.1:3006/api/trpc/exchangeRates.getLatest` devuelve las tasas esperadas antes de mover el tráfico. La configuración previa de Nginx, el respaldo de PostgreSQL y el programa de comparación están en `~/.local/state/bcv-go-cutover/58b6acf/`.
2. Restaurar el upstream de Node. Validar y recargar Nginx:

```sh
ops="$HOME/.local/state/bcv-go-cutover/58b6acf"
sudo /usr/bin/cp "$ops/nginx.node.conf" /etc/nginx/sites-available/cambio
sudo /usr/sbin/nginx -t && sudo /usr/bin/systemctl reload nginx
```

3. Confirmar una lectura pública y esperar a que las peticiones en curso a Go terminen. Para devolver también la ingesta, poner `BCV_INGEST_ENABLED=false` en `~/.config/bcv-rates/ingest.env` y reiniciar `cambio-api-go`. Una vez terminado el proceso anterior, poner `BCV_INGEST_ENABLED=true` en `~/apps/bcv-rates/.env` y reiniciar `cambio-api`. Verificar el refresco de arranque en sus logs y guardar con `pm2 save`. Ambos procesos siguen usando la misma base con los datos recibidos hasta el momento de la reversión.

## Objetivo y criterio de salida

Sustituir NestJS por un binario Go en el VPS. La web, las instalaciones existentes de la app y los consumidores con clave de servidor deben seguir usando el mismo dominio, las mismas credenciales y el mismo contrato HTTP. PostgreSQL conserva sus datos e historial de migraciones.

El retiro de Node requiere una suite de contrato en verde contra ambos servidores, pruebas del scraper y el importador, compilación de ambos clientes, una publicación del BCV procesada por Go y un ensayo de vuelta a Node que conserve las escrituras hechas por Go.

## 1. Establecer la referencia en Node

Crear una suite TypeScript fuera de las dos implementaciones, parametrizada por URL. Usar el cliente tRPC instalado en el monorepo y peticiones HTTP directas para verificar también lo que recibe un consumidor externo. Hoy los tests versionados cubren el paquete de dominio. El workflow de PR ejecuta lint, tipos y build. Incorporar allí las pruebas de contrato como verificación de PR.

Ejecutar Node como proceso con PostgreSQL real y las migraciones del repo. Preparar dos bases de prueba desechables a partir del mismo estado, una por implementación. Controlar el reloj, servir HTML del BCV desde un servidor local y usar Firebase Auth Emulator con dos usuarios. Añadir a Node los controles mínimos para fijar el reloj y desactivar tanto el refresco de arranque como el cron en las pruebas HTTP. Ejecutar por separado los casos que sí prueban el refresco.

| Superficie | Comportamiento a demostrar |
| --- | --- |
| Transporte | Consultas GET, mutaciones POST, peticiones individuales y por lotes reales, orden de respuestas, éxito y error en el mismo lote, códigos HTTP y tRPC, método o procedimiento inválido, CORS y preflight de la web. |
| exchangeRates.getLatest | USD y EUR por separado, base vacía, moneda ausente, tasa anterior y próxima publicada. Probar a ambos lados de medianoche de Caracas y con la exigencia de clave interna activada y desactivada. |
| exchangeRates.getByDate | Día ISO en UTC, fecha inválida, huecos entre publicaciones, fecha anterior a la primera tasa y posterior a la última. Validar los decimales como texto, fechas UTC con milisegundos y campos nulos. |
| historicalRates.getHistory | Orden descendente, límite explícito y valor por defecto de 30. Usuario Firebase, clave interna sola (solo USD), ambas identidades y credenciales ausentes o inválidas. Incluir el nombre configurable de la cabecera. |
| customRates.list/create/update/delete | Dos usuarios, orden por etiqueta, normalización, formatos de importe, precisión, cupo configurable, duplicados, actualización parcial, borrado y registros ajenos. Verificar respuesta y filas persistidas. |
| account.delete | Limpia las tasas del usuario, deja intactas las del segundo y permite repetir la operación. La eliminación de la identidad Firebase corresponde a web y móvil. |
| Scraper y CSV | Alta, repetición, corrección de una sola moneda, HTML incompleto, timeout y política TLS del BCV. Verificar atomicidad del refresco y que una tasa idéntica conserve fetchedAt. Probar importación inicial, repetida y con --replace en una base desechable. |

Registrar las respuestas de Node y el estado esperado de las tablas. Comparar campos de negocio exactamente. Para IDs nuevos y tiempos generados, verificar formato, relaciones y orden temporal. Caracterizar por separado defectos detectados, como la posible carrera entre contar tasas y crear una al alcanzar el cupo. Cada corrección necesita su propio caso de regresión y una decisión explícita sobre el cambio de comportamiento. La fase termina al reproducir la suite completa en verde desde bases limpias.

## 2. Probar el contrato desde Go

Crear `apps/api-go` con un único módulo Go, HTTP estándar, un pool PostgreSQL y consultas SQL parametrizadas. Separar el adaptador HTTP, las consultas y la lógica de tasas para poder probarlas individualmente. Mantener una única fuente de migraciones SQL. Durante la convivencia seguirá aplicándolas Prisma.

El primer corte implementa `exchangeRates.getByDate` de extremo a extremo. El cliente real debe poder leerlo por `/api/trpc`, realizar un lote y recibir un error de validación que pueda interpretar. Esta prueba resuelve el riesgo de transporte antes de multiplicar handlers. Mover el contrato TypeScript ya desacoplado de Prisma desde `apps/api/src/trpc/app-router.type.ts` a un paquete compartido. Compilar web y móvil contra ese paquete y conservar los casos de compatibilidad para las versiones distribuidas.

## 3. Portar por entregas verificables

1. **Lecturas de tasas.** Completar `getLatest` y sus reglas de vigencia. Comparar todas las lecturas con Node sobre los mismos datos iniciales, incluidos registros históricos.
2. **Identidad e histórico.** Verificar tokens con Firebase Admin para Go, aplicar la clave interna según configuración y portar `getHistory`. Cubrir también Firebase caducado junto a una clave interna válida.
3. **Tasas personales y cuenta.** Portar los cinco procedimientos de escritura y consulta de usuario. PostgreSQL usa `DECIMAL(20,10)`. Go debe generar los UUIDv7 y mantener `updatedAt` que hoy aporta Prisma. Probar que Node pueda leer, modificar y borrar registros creados por Go y viceversa.
4. **Ingesta y operación.** Portar scraper e importador CSV. Mantener el refresco inicial asíncrono y los horarios 17:10, 19:10 y 23:10 de Caracas. Hacer seleccionable el proceso responsable de la ingesta antes de levantar Go junto a Node. El conmutador debe gobernar también el arranque. Validar el presupuesto combinado de conexiones PostgreSQL.

Cada entrega añade tests unitarios Go para la lógica nueva y debe pasar su grupo de contrato más todos los grupos anteriores. El corte de producción requiere la matriz completa. Medir errores y latencia de lecturas sobre el mismo conjunto de datos y comparar con Node.

## 4. Ensayo, corte y reversión

1. Ensayar en una copia representativa de la base. Ejecutar los flujos de web y móvil y una lectura con clave de servidor. Ensayar también el regreso a Node después de crear y actualizar datos con Go.
2. En el VPS, preparar el binario versionado y una unidad systemd. Levantar Go en loopback, por ejemplo en el puerto 3007, mientras Nginx dirige el tráfico a Node en 3006. Go comienza con credenciales de lectura y la ingesta desactivada. Comparar lecturas equivalentes. Las mutaciones de producción se ejecutan una sola vez.
3. Con respaldo recuperable verificado, habilitar el rol de escritura de Go y comprobar que está listo para servir con PostgreSQL. Cambiar el upstream completo de Nginx, validar con `nginx -t` y recargar. Un lote tRPC puede abarcar varios módulos. Transferir la ingesta deteniendo primero el refresco anterior y esperando a que termine cualquier ejecución en curso.
4. Verificar el dominio público, autenticación, lecturas y una mutación controlada. Observar errores, latencia, conexiones, última ingesta y avance de la fecha valor. Conservar el proceso o release Node listo para volver hasta verificar una publicación real y el siguiente cambio de vigencia en Caracas.
5. Ante errores de autenticación, discrepancias de tasas o fallos de escritura, desactivar la ingesta Go, drenar operaciones en curso, devolver el upstream a Node y reactivar su ingesta. Se mantiene el estado actual de PostgreSQL, incluidas las escrituras válidas recibidas tras el corte.
6. Retirar Nest y la entrada PM2 cuando termine la observación. Antes de retirar Prisma, trasladar las migraciones SQL con una línea base verificada contra una copia existente y una instalación vacía. Conservar el CSV, el comando de importación y los comandos de desarrollo y CI que usan los clientes. Los siguientes deploys manuales compilan el nuevo binario en otro directorio, verifican su versión, activan la release y conservan la anterior para reversión.

## Despliegue manual durante la transición

Para el backend Node actual, entrar al VPS con el usuario que administra PM2 y situarse en la raíz del checkout de producción en la rama main. Usar el entorno de producción existente. Si se usa el archivo `.env` de la raíz, protegerlo con permisos del usuario del servicio y revisar los nombres en `apps/api/.env.example`. Las opciones de acceso interno y Firebase forman parte del despliegue.

Con el árbol de trabajo limpio, registrar la revisión activa y actualizar por avance rápido. Ejecutar los comandos en orden y detenerse si alguno falla.

```sh
git status --short --branch
git rev-parse HEAD
git pull --ff-only origin main
pnpm install --frozen-lockfile
export DOTENV_CONFIG_PATH="$PWD/.env"
pnpm --filter @bcv-rates/api db:generate
pnpm --filter @bcv-rates/api build
```

Revisar si la release incluye migraciones pendientes y comprobar el respaldo de PostgreSQL antes de aplicarlas. El comando de Prisma aplica solo las pendientes. Reiniciar la aplicación del proyecto y comprobar una consulta de lectura estable.

```sh
pnpm --filter @bcv-rates/api db:migrate:deploy
pm2 startOrReload ecosystem.config.js --only cambio-api --env production
curl --fail --silent --show-error --get \
  --data-urlencode 'input={"date":"2026-01-10"}' \
  'http://127.0.0.1:3006/api/trpc/exchangeRates.getByDate'
```

Comprobar que el JSON contiene `result.data` con USD y EUR, repetir la lectura por el dominio público y revisar los logs de `cambio-api`. Guardar la configuración con `pm2 save` tras validar. Si cambia la configuración de Nginx, revisar el diff con la instalada, mantener una copia previa, instalar la nueva y ejecutar `nginx -t` antes de recargar el servicio. El despliegue de la API se opera desde el VPS. GitHub Actions conserva las verificaciones de PR.

## Implementación y verificación local

Go vive en `apps/api-go`. Web y móvil importan los tipos de `@bcv-rates/api-contract`. Las migraciones de Prisma siguen siendo la fuente de esquema para ambos servidores. Desde la raíz, con Docker, OpenSSL, pnpm, Node 24 y la versión Go de `apps/api-go/go.mod`, ejecutar en orden:

```sh
pnpm install --frozen-lockfile
pnpm test:api:node
pnpm test:api:go
pnpm test:api:interop
```

Cada comando crea y elimina su propio PostgreSQL 18 y emulador de Firebase. Las dos primeras ejecuciones usan el mismo archivo de casos e incluyen el importador y el scraper. La tercera levanta ambos procesos sobre una base común y verifica la reversión de escrituras, el cupo concurrente, el CSV del repositorio y los errores HTTP que muestran los clientes.

Go toma la configuración del entorno del proceso. Usa el puerto 3007 por defecto. En Go la ingesta requiere `BCV_INGEST_ENABLED=true`. En Node continúa activa por defecto y se puede apagar con `BCV_INGEST_ENABLED=false`. Aislar la configuración de cada proceso durante la convivencia. El importador Go se invoca desde la raíz con `bcv-api import-historical --file ruta/al/archivo.csv`. En el modo `--replace`, Go confirma el reemplazo en una única transacción.

## Publicar el binario Go manualmente en el VPS

La unidad de ejemplo en `deploy/systemd/cambio-api-go.service` usa el usuario de servicio `bcv-rates`, el checkout `/opt/bcv-rates` y un archivo de entorno exclusivo `/etc/bcv-rates/go.env`. Adaptar esas rutas y el usuario a la instalación real. En el primer despliegue, preparar el archivo de entorno con las opciones de PostgreSQL, Firebase, CORS, clave interna y política TLS de la API. Para el ensayo asignar `NODE_ENV=production`, `PORT=3007` y `BCV_INGEST_ENABLED=false`.

Desde el checkout en main, registrar la revisión activa y ejecutar los comandos en orden. Ejecutar `go build` con el usuario de despliegue. El directorio de releases debe ser escribible por ese usuario y legible por el servicio.

```sh
git pull --ff-only origin main
release_dir="/opt/bcv-rates/releases/$(git rev-parse HEAD)"
mkdir -p "$release_dir"
(cd apps/api-go && go build -trimpath -o "$release_dir/bcv-api.new" .)
mv "$release_dir/bcv-api.new" "$release_dir/bcv-api"
ln -sfn "$release_dir" /opt/bcv-rates/releases/current.next
mv -Tf /opt/bcv-rates/releases/current.next /opt/bcv-rates/releases/current
```

Instalar la unidad adaptada en `/etc/systemd/system/cambio-api-go.service` la primera vez o cuando cambie. Entonces ejecutar `sudo systemctl daemon-reload`. Para activar el binario y verificar el puerto privado:

```sh
sudo systemctl restart cambio-api-go
curl --fail --silent --show-error http://127.0.0.1:3007/api/health
curl --fail --silent --show-error --get \
  --data-urlencode 'input={"date":"2026-01-10"}' \
  http://127.0.0.1:3007/api/trpc/exchangeRates.getByDate
```

Para el corte, seguir el procedimiento de ensayo y reversión de la sección 4. Con Node en 3006 y listo para recibir tráfico de vuelta, cambiar solo el destino del upstream a 3007. Completar la transferencia de ingesta con un solo proceso activo y verificar las lecturas por el dominio público. Activar el arranque de Go tras reinicios del VPS con `sudo systemctl enable cambio-api-go` cuando quede elegido como servicio permanente. Para regresar a un binario Go anterior, apuntar el enlace `current` a su directorio de revisión y reiniciar la unidad.
