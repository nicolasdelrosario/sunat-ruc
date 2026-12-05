# RUC Perú

API en Go para consultar el padrón, la ficha y diez secciones de SUNAT por RUC.

![GET /v1/ruc/{ruc} junto a un mapa del Perú](docs/assets/ruc-peru.svg)

## Primera consulta

Necesitas Docker Compose, acceso saliente a SUNAT y espacio para los ZIP y dos copias del padrón SQLite. Desde la raíz del proyecto, arranca la API y Redis. [Desplegar en Azure](docs/despliegue-azure.md).

```sh
docker compose up -d --build --wait
curl -i http://127.0.0.1:8080/health
```

En el primer arranque, `/health` responde `503` mientras se importa el padrón. Cuando responda `200`, obtén el token y consulta un RUC de once dígitos.

```sh
API_TOKEN="$(docker compose exec -T api sunat-ruc token)"
curl -sS -H "Authorization: Bearer $API_TOKEN" \
  http://127.0.0.1:8080/v1/ruc/20611062169
```

**Extracto de la respuesta**

```json
{
  "ruc": "20611062169",
  "contribuyente": {
    "razon_social": "LETYMIND TECHNOLOGIES S.A.C.",
    "estado": "ACTIVO",
    "condicion": "HABIDO"
  },
  "consulta_sunat_en": "2026-12-05T02:03:39.037Z"
}
```

<details>
<summary>Hacer la misma consulta en PowerShell</summary>

```powershell
$token = docker compose exec -T api sunat-ruc token
Invoke-RestMethod -Uri http://127.0.0.1:8080/v1/ruc/20611062169 -Headers @{Authorization = "Bearer $token"}
```

</details>

## Interpretar la respuesta

Un `200` incluye los datos del padrón y una captura completa de SUNAT. Para comprobar su antigüedad, usa `consulta_sunat_en`. Este campo conserva la fecha del dato más reciente de la captura, incluso cuando procede de caché.

| Campo | Contenido |
| --- | --- |
| `contribuyente` | Razón social, estado, condición, domicilio fiscal por componentes y locales anexos del padrón. Un domicilio que SUNAT publica sin desglosar aparece en `domicilio_fiscal.sin_desglosar`. |
| `detalle_sunat` | Ficha y diez secciones de la misma captura. Cada sección indica `estado`, `consultado_en` y `datos`. Las tablas contienen `columnas` y `filas`. |
| `padron` | Versión, fecha y conteos de la importación local usada para la consulta. |

Una sección `disponible` contiene una respuesta verificada. Por ejemplo, deuda coactiva puede contener un mensaje de SUNAT que confirme la ausencia de deuda. Una sección `sin_datos` indica que SUNAT confirmó la ausencia de registros. Si falla una actualización, Redis puede servir una captura completa de menos de siete días con su fecha original. Las secciones que superan `SUNAT_CACHE_TTL` llevan `desactualizado: true`.

| HTTP | Qué significa en `/v1/ruc/{ruc}` |
| --- | --- |
| `200` | El RUC figura en el padrón y la captura está completa. |
| `400` | El RUC debe tener exactamente once dígitos. |
| `401` | Falta el token Bearer o es inválido. |
| `404` | SUNAT confirmó la ausencia del RUC y el padrón no la contradice. |
| `503` | Falta el padrón, el contribuyente o una captura completa utilizable. El cuerpo es `{"error":"fuentes_indisponibles"}`. |

## Configuración

Compose lee las variables de `.env` en la raíz del proyecto. Al arrancar sin un `API_TOKEN` configurado, la API genera uno y lo guarda como `api-token` en el volumen del padrón para reutilizarlo al reiniciar. [Ver archivo de ejemplo](.env.example).

| Variable | Valor predeterminado | Uso |
| --- | --- | --- |
| `API_TOKEN` | Generado automáticamente | Token Bearer de al menos 24 caracteres si deseas configurar uno propio. |
| `API_BIND` | `127.0.0.1` | Interfaz publicada por Compose. Para acceso de otros equipos, usar una red interna y TLS en el proxy o balanceador. |
| `API_PORT` | `8080` | Puerto publicado por Compose. |
| `SUNAT_ONLINE` | `true` | Habilita las consultas nuevas al portal y al gateway configurado. Con `false`, el detalle solo puede proceder de una captura completa en Redis. |
| `SUNAT_GATEWAY_URL` | Vacío | URL base HTTPS del respaldo, antes de `/v1/ruc/`. Configurar junto con su clave. |
| `SUNAT_GATEWAY_API_KEY` | Vacío | Credencial que se envía en el encabezado `apikey` del gateway. |
| `SUNAT_CACHE_TTL` | `24h` | Vigencia de los datos del portal, entre `1m` y `168h`. Redis puede conservar hasta siete días de datos para responder durante fallas. |
| `SUNAT_TIMEOUT` | `30s` | Plazo total compartido por el portal y el gateway para obtener la captura. Admite de `1s` a `30s`. |
| `SUNAT_RETRIES` | `1` | Reintentos transitorios para toda la consulta directa al portal. Usa `0` para desactivarlos. |

### Padrón y disponibilidad

`GET /health/live` comprueba que el proceso atiende peticiones. `GET /health` devuelve el estado, la fecha y los conteos de la última importación válida. El importador busca actualizaciones cada 24 horas. Si falla la descarga o la importación, conserva el padrón anterior y reintenta tras 15 minutos. Cuenta los identificadores alfanuméricos omitidos y conserva la primera fila publicada de cada RUC duplicado.

### Fuentes de detalle

La API busca primero una captura en Redis. Cuando necesita actualizarla, consulta el portal público. Si el portal falla o entrega datos incompletos, puede recuperar una captura del gateway configurado. Redis permanece en la red de Compose y usa el prefijo `sunat-ruc:v2:` para separar las capturas completas de las entradas parciales antiguas. Un fallo de lectura de Redis da lugar a un `503`.

Ante fallos transitorios de red o respuestas `502`, `503` o `504` del portal, la API puede repetir una llamada dentro de `SUNAT_TIMEOUT`. Un `403`, una verificación humana o un `429` detienen las llamadas a esa fuente. Cada proveedor tiene su propia pausa y la API respeta `Retry-After` ante un `429`.

El gateway debe confirmar el RUC, las diez secciones y la fecha de captura. Si su reloj se adelanta hasta 250 ms, la API espera hasta la hora declarada dentro del mismo plazo y valida la respuesta recibida. Un adelanto mayor invalida la captura. En deuda coactiva y otros tributos, el gateway entrega texto plano. La API reconoce el mensaje oficial de ausencia y descarta la captura si el texto anuncia registros sin aportar filas verificables.

Para investigar un `503`, ejecuta `docker compose logs --since=10m api`. Los fallos de consulta identifican el proveedor, la etapa, la causa y el código HTTP cuando hubo respuesta.

## Desarrollo y pruebas

Para trabajar sin Docker, usa Go 1.26 o superior y un Redis accesible. Ejecuta `go run .` para servir la API en `127.0.0.1:8080`. Por defecto usa `./data` y Redis local. Puedes ajustar `DATA_DIR`, `LISTEN_HOST`, `PORT` y `REDIS_ADDR`.

```sh
go test -race ./...
go test -run '^$' -bench . -benchmem
```

Las pruebas de aceptación usan el RUC `20611062169`. Requieren un padrón importado y un Redis accesible desde Go. Ambas usan claves de prueba nuevas y comparan la respuesta original con la que sirve Redis al desactivar las fuentes externas.

```sh
SUNAT_TEST_DATA_DIR=/ruta/al/directorio-del-padron \
SUNAT_TEST_LIVE_REDIS_ADDR=127.0.0.1:6379 \
go test -run '^(TestGatewayFallbackRedis|TestLiveRUC)$' -count=1 -v
```

`TestLiveRUC` consulta las fuentes reales y puede usar el gateway si se exportan `SUNAT_GATEWAY_URL` y `SUNAT_GATEWAY_API_KEY`. `TestGatewayFallbackRedis` simula un bloqueo del portal y la respuesta del gateway.

Para importar archivos locales, apunta `PADRON_ARCHIVE_DIR` al directorio que contiene `padron_reducido_ruc.zip` y `padron_reducido_local_anexo.zip`. Con esos ZIP, `SUNAT_TEST_ARCHIVES=/ruta/a/los/zip go test -run TestOfficialPadron -v -count=1 -timeout 30m` comprueba la importación completa y una consulta con locales anexos.

## Fuentes de SUNAT

- [Descarga del padrón reducido y los locales anexos](https://www.sunat.gob.pe/descargaPRR/mrc137_padron_reducido.html)
- [Portal público de consulta RUC](https://e-consultaruc.sunat.gob.pe/cl-ti-itmrconsruc/FrameCriterioBusquedaWeb.jsp)
