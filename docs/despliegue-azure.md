# Desplegar RUC Perú en Azure

En una VM Linux, Docker Compose levanta la API y Redis. Un disco de datos administrado conserva el padrón SQLite y el token generado por la API. Los comandos siguientes se ejecutan desde la raíz del proyecto en la VM.

## Preparar la máquina y el disco

1. Crea una VM Ubuntu con acceso por SSH, instala Docker Engine con el complemento Compose y copia el proyecto a la VM. La API necesita salida HTTPS hacia SUNAT y, si lo configuras, hacia el gateway. [Crear una VM Linux en Azure](https://learn.microsoft.com/es-es/azure/virtual-machines/linux/quick-create-portal) · [Instalar Docker en Ubuntu](https://docs.docker.com/engine/install/ubuntu/)
2. Conecta un disco de datos administrado, móntalo en `/srv/ruc-peru` y configura su montaje por UUID en `/etc/fstab` para que persista tras un reinicio. El padrón medido ocupa **1,7 GiB**. Al actualizar conviven dos copias de SQLite y los dos ZIP. Un disco dedicado de **16 GiB** deja margen para ese tamaño de referencia. [Montar un disco administrado](https://learn.microsoft.com/es-es/azure/virtual-machines/linux/disks-format-mount-data-disks-linux)
3. Comprueba el montaje antes de crear el directorio que utilizará la API.

```sh
mountpoint /srv/ruc-peru && df -h /srv/ruc-peru && sudo mkdir -p /srv/ruc-peru/padron
```

## Conectar el almacenamiento y arrancar

Crea `compose.override.yaml` junto a `compose.yaml` en la VM. Compose combina ambos archivos y usa el directorio del disco para el destino `/data`.

```yaml
services:
  api:
    volumes:
      - type: bind
        source: /srv/ruc-peru/padron
        target: /data
        bind:
          create_host_path: false
```

En una instalación nueva, la API descargará el padrón. Si migras una instalación existente, detén la API de origen y copia el contenido de su volumen `/data` al directorio del disco, conservando los permisos. Incluye `api-token` si tus clientes usan el token autogenerado.

```sh
test -e .env || (umask 077 && cp .env.example .env)
```

En `.env`, conserva `API_BIND=127.0.0.1` y `API_PORT=8080`. Puedes dejar `API_TOKEN` vacío para generar un token o configurar el de tus clientes. Para habilitar el respaldo, define `SUNAT_GATEWAY_URL` y `SUNAT_GATEWAY_API_KEY` juntos. Guarda los valores reales de producción solo en la VM o en tu gestor de secretos.

```sh
docker compose config --quiet
docker compose build api
docker compose run --rm --no-deps --user root --entrypoint chown api app:app /data
docker compose up -d --wait
```

El comando `chown` prepara el directorio del disco para el usuario `app` con el que se ejecuta el servicio. Para desplegar una versión posterior, ejecuta `docker compose up -d --build --wait`.

## Comprobar la primera carga

```sh
curl -i http://127.0.0.1:8080/health/live
curl -i http://127.0.0.1:8080/health
```

`/health/live` devuelve `200` cuando el proceso atiende peticiones. Durante la primera importación, `/health` devuelve `503`. Puedes seguirla con `docker compose logs -f api`. Cuando `/health` devuelva `200` con la versión y los conteos del padrón, prueba la [consulta autenticada del README](../README.md#primera-consulta).

## Dar acceso por HTTPS

Configura un nombre DNS accesible a tus clientes y un proxy inverso en la misma VM. El proxy debe presentar un certificado TLS válido para ese nombre, reenviar la petición a `http://127.0.0.1:8080` y conservar el encabezado `Authorization`. En el grupo de seguridad de red de Azure, permite TCP 443 desde la red de los clientes y limita SSH al origen administrativo. El puerto 8080 queda en la interfaz local y Redis en la red interna de Compose. [Grupos de seguridad de red en Azure](https://learn.microsoft.com/es-es/azure/virtual-network/network-security-groups-overview)

La configuración de Compose y las rutas de salud se verificaron en Docker local. El montaje tras un reinicio y el acceso HTTPS con el certificado de tu dominio se comprueban en la VM.
