# Auditoría de BookOrbit para Kindle · 28 de diciembre de 2026

Para instalar las correcciones utiliza la [actualización v1.6.1](https://github.com/luisyr1/bookorbit-kindle/releases/tag/v1.6.1). El ZIP y la suma del apartado de pruebas identifican la compilación local previa a la publicación.

La auditoría se hizo con el cliente `ba1cb28`. Parte de [`a741820`](https://github.com/luisyr1/bookorbit-kindle/commit/a7418205350cb45cfeaa0577738daf5a899a9469), que ya incluye los arreglos de sintaxis para Mesquite y de renovación temporal. La revisión `d2cc243` añade pruebas y cambios de integración continua. El programa instalado es el mismo.

El síntoma de conexión se reprodujo con un servidor de prueba. En el Kindle afectado todavía falta distinguir entre un fallo de Wi-Fi, una sesión local desactualizada y un rechazo del servidor. No se usaron credenciales, libros ni cuentas reales.

## Qué se corrigió

| Área | Fallo observado o reproducido | Cambio y comprobación |
| --- | --- | --- |
| Cuenta y sesión | Un cambio de cuenta fallido podía retirar una sesión válida. Varias consultas simultáneas podían repetir una renovación fallida. | Se verifica la cuenta antes de guardarla. Doce consultas comparten un intento y una consulta posterior puede reintentarlo. La nueva cuenta puede renovar aunque la anterior siga esperando. |
| Diagnóstico | El Kindle podía mostrar un error genérico al fallar el servicio local o entrar sin datos para renovar la sesión. | **Ajustes → Cuenta y conexión → Comprobar conexión** comprueba la cuenta guardada. Hay avisos distintos para sesión local, DNS, espera agotada, certificado y renovación ausente. |
| Avance de lectura | Se quedaban lotes pendientes. Una respuesta antigua o un cierre inmediato podían sustituir la última posición. | Se recorren lotes de 25 y solo se aplica la respuesta de la revisión enviada. Se probaron 53 cambios, un avance concurrente, rechazos parciales y el conflicto después de retirar y descargar otra vez el libro. |
| Biblioteca y descargas | Se mezclaban cachés entre cuentas. Al perder la red fallaban la paginación, los filtros y algunos libros con EPUB y PDF. | La caché y el progreso pertenecen al servidor y usuario verificados. Los filtros locales usan los datos aprendidos en línea. **Offline** sigue mostrando todas las copias del dispositivo. |
| Almacenamiento y marcas | Respuestas vacías, páginas HTML de inicio de sesión o un error de escritura podían parecer operaciones correctas. | Se comprueban libros e imágenes, se conserva la posición ante respuestas incompletas y se avisa de archivos de estado ilegibles. Retirar una descarga exige confirmación y mantiene marcas y progreso. Las marcas antiguas se muestran sin enviarlas al vincular una copia. |
| EPUB | Algunas notas quedaban detrás de la zona táctil y los capítulos omitidos alteraban las referencias de posición. | Se conservan las referencias originales del EPUB, se resuelven enlaces e índices anidados y se regresa al texto sin guardar la nota como avance. |
| PDF | Fallaban títulos anidados del índice. Una página que no se había mostrado podía aparecer como leída. Una imagen truncada impedía reintentar. | El lector coteja el índice con la salida real de MuPDF, conserva la página visible ante errores y vuelve a generar imágenes incompletas. Se cancela la búsqueda al salir. |
| Pantallas y preferencias | El catálogo invadía los controles inferiores en pantallas pequeñas. Cambiar de vista podía deshacer ajustes de lectura. | Se ajustan las filas al espacio disponible. Los cambios de preferencias se combinan por campo y se comprueban después de volver a leer el disco. |
| Peticiones | Un libro disponible sin archivo compatible podía bloquear la cola. Una respuesta ambigua parecía confirmar una petición. | Se omiten archivos no utilizables, se reintenta la consulta de estado y se descartan respuestas de una cuenta anterior. Se pide comprobar la lista antes de repetir un envío sin confirmar. |
| Portadas y suspensión | Una portada tardía podía sustituir la selección más reciente. Un fallo podía dejar sin restaurar el salvapantallas. | Se valida la imagen antes de activar la portada. Las órdenes de FBInk y LIPC se probaron con dobles locales, incluidos fallos al restaurar la pantalla. |
| Instalación y arranque | Una interrupción podía dejar un cliente parcial o un bloqueo de arranque. | El instalador USB prepara y comprueba los archivos y guarda el cliente anterior. El lanzador valida la sesión local, recupera una interfaz interrumpida y comprueba qué proceso pertenece a BookOrbit. |

## Resultado de las pruebas locales

- **67 pruebas de Go** con el detector de carreras y `go vet`. Cuatro repeticiones adicionales con orden aleatorio. La cobertura de sentencias pasó de 1.112 de 2.908 (38,2 %) a 2.667 de 3.562 (74,9 %). La medición final incluyó un EPUB de prueba y el ZIP generado.
- **Chromium** en 600 × 800, 758 × 1024, 1024 × 758, 1000 × 1200, 1072 × 1448, 1236 × 1648 y 1264 × 1540. Se midieron los límites del catálogo y los controles, y se probaron enlaces a notas y fallos de página PDF. El control de sintaxis ES5 también rechaza declaraciones de función dentro de bloques incompatibles con Mesquite antiguo.
- **WebKitGTK 2.54** con perfil temporal, página `file://`, sesión local y ejecutable ARMv7 en QEMU. A 1236 × 1648 se abrió un EPUB sin red, se pasó de capítulo y se comprobó la posición guardada. El servicio local se inició en un puerto libre.
- **Conexión de extremo a extremo** en PC y en ARMv7 emulado. Se simuló un 401, un 503 durante la renovación y una renovación posterior correcta. Una contraseña incorrecta conservó la cuenta anterior. Tras descargar, leer sin conexión y reiniciar el servicio, se reanudó el texto y se envió un único avance.
- **Compilación completa** con Podman sin privilegios, Go 1.23.12, MuPDF 1.24.10-r0 y FBInk. Se ejecutaron las pruebas ARM con las herramientas compiladas y con la base oficial v1.1.0. Se ejecutaron localmente los pasos del flujo de GitHub en una copia limpia, incluidas las seis pruebas de instalación y lanzamiento.
- **Compatibilidad con [la PR #8](https://github.com/luisyr1/bookorbit-kindle/pull/8)**. La combinación temporal con `735b53d` pasó las pruebas de Go, la compilación ARM y los tests de JavaScript del lector sin conflictos. El paquete de pruebas no incluye esa rama experimental.

Los comandos figuran en el [README](../README.md#testing-locally-on-desktop). El contraste con la API usa el [código del servidor BookOrbit en la revisión consultada](https://github.com/bookorbit/bookorbit/tree/ccc47765b8e5651f3d5dd6e461e2b8a1e0bd39d8/server/src/modules). La instalación de destino puede usar otra versión.

## Paquete de prueba y vuelta atrás

El archivo `bookorbit-kindle-pruebas-ba1cb28-armhf.zip` pesa 3.674.616 bytes. Su SHA-256 es `de27fb596b730334621f6a5beba952a33b7870cf6f5f1bdf456cf44bd9c85518`. El identificador interno continúa en `v1.6.0`. Para distinguir esta compilación usa el nombre del archivo y su suma.

1. Si el Kindle ya tiene BookOrbit con MuPDF y FBInk, cierra la aplicación. Para una instalación desde cero, usa primero [la base completa v1.1.0](https://github.com/luisyr1/bookorbit-kindle/releases/tag/v1.1.0).
2. Conecta el Kindle por USB. Guarda en el ordenador una copia privada de `bookorbit/` y `documents/BookOrbit.sh`.
3. Extrae el ZIP en la raíz y **combina las carpetas**. Sobrescribe solo los archivos coincidentes. La extracción manual carece de reversión automática.
4. Expulsa el dispositivo, abre BookOrbit desde la biblioteca y comprueba la conexión. Los doce archivos del ZIP se verificaron contra el directorio compilado. La prueba conservó los 22 archivos de dependencias de la base y los datos de usuario de ejemplo.
5. Para volver atrás, cierra BookOrbit y restaura el lanzador, `bookorbit/bin/bookorbitd` y `bookorbit/ui/` de la copia previa. Conserva los libros y el estado de lectura actual. Guarda otra copia del estado si vas a probar una versión anterior.

## Comprobaciones pendientes en el dispositivo

- Arrancar dos veces desde la biblioteca y comprobar Inicio, Biblioteca, Ajustes y Offline. Confirmar que no aparece una pantalla vacía y que se leen los controles inferiores.
- Abrir **Comprobar conexión** antes y después de suspender el Kindle. Repetir tras la caducidad habitual de la sesión del servidor. Si faltan los datos de renovación, iniciar sesión otra vez y repetir.
- Descargar un EPUB y un PDF de prueba. Desconectar el Wi-Fi, avanzar, cerrar y comprobar la posición al reabrir. Abrir una nota del EPUB y volver. Probar el índice y el cambio de página del PDF.
- Volver a conectar el Wi-Fi y pulsar **Sincronizar avances**. Confirmar la posición en otro cliente y que desaparece el contador de pendientes.
- Probar la suspensión normal y después la portada opcional. Desactivarla y verificar que vuelve el salvapantallas de Kindle. Comprobar los botones físicos donde estén disponibles.

Si reaparece el fallo, anotar modelo, firmware, versión del servidor, método de acceso, tiempo transcurrido desde el inicio de sesión y texto exacto del aviso. Ocultar la dirección del servidor y el nombre de usuario en las fotos. No adjuntar credenciales, claves, archivos de configuración ni la sesión local.
