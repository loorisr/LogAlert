# LogAlert

Surveille les journaux et les événements de vos conteneurs Docker et vous prévient
par **Pushover**, **e-mail**, ntfy ou webhook.

C'est une réécriture en Go de [LoggiFly](https://github.com/clemcer/LoggiFly), qui lit
**la même configuration (v2)** : fichier YAML, variables d'environnement et labels Docker.
Un seul binaire, sans Python, pour `linux/amd64`.

| Mesuré côte à côte¹  | LogAlert | LoggiFly 2.2.0 |
|----------------------|---------:|---------------:|
| Image à télécharger  |   4,6 Mo |        33,8 Mo |
| Mémoire              |   6,7 Mo |          43 Mo |
| CPU sur 30 s         |   0,36 s |         2,67 s |

<sub>¹ 9 à 11 conteneurs, dont un qui écrit 3 000 lignes par seconde, même configuration. Les deux ont envoyé les mêmes notifications.</sub>

## Démarrer

```sh
mkdir config && cp config.example.yaml config/config.yaml   # puis modifiez-le
docker compose up -d
```

**Si vous venez de LoggiFly**, gardez votre `config.yaml`, vos variables et vos volumes. Remplacez
l'image par `ghcr.io/loorisr/logalert:latest` (voir [`compose.yaml`](compose.yaml)) et supprimez la section `healthcheck:`, qui
lance Python : l'image a son propre contrôle de santé. Pour vérifier avant de basculer :

```sh
docker compose run --rm logalert validate
docker compose run --rm logalert test --container web "ERROR: disk full"
```

`validate` contrôle la configuration et l'affiche sans les secrets. `test` montre ce qu'une ligne
déclencherait, sans rien envoyer (sauf avec `--send`, pratique pour essayer Pushover et l'e-mail).

> Ne faites pas tourner LogAlert et LoggiFly ensemble avec une règle `container_name: "*"` :
> chacun lirait les alertes de l'autre dans ses journaux et y répondrait sans fin.

## Configuration

La [documentation de LoggiFly](https://clemcer.github.io/LoggiFly/) s'applique.
[`config.example.yaml`](config.example.yaml) donne un point de départ. Le fichier est relu
automatiquement quand il change ; s'il est invalide, la configuration précédente reste active.

### Pushover

```
pover://CLÉ_UTILISATEUR@JETON_APPLICATION
pover://CLÉ_UTILISATEUR@JETON_APPLICATION/telephone?priority=high&sound=siren
```

| Paramètre | Valeurs |
|---|---|
| `priority` | `low`, `moderate`, `normal`, `high`, `emergency` (avec `retry` et `expire` en secondes) |
| `sound`, `url`, `url_title` | voir l'API de Pushover |
| `format=html` | interprète le HTML du message |
| `overflow=split` | envoie les messages de plus de 1 024 caractères en plusieurs fois au lieu de les couper |

Pushover n'accepte pas de fichier texte : `attach_logfile` n'y a pas d'effet, contrairement à l'e-mail.

### E-mail

```
mailtos://moi:motdepasse@gmail.com
mailtos://moi%40example.com:motdepasse@smtp.example.com?from=alerte@example.com&to=a@example.com,b@example.com
```

`mailtos://` utilise STARTTLS (port 587), ou TLS direct avec le port 465 ou `mode=ssl`. `mailto://` n'est
pas chiffré. Dans l'utilisateur et le mot de passe, encodez les caractères spéciaux (`@` → `%40`).
Autres paramètres : `cc`, `bcc`, `reply`, `name`, `format=html`. Gmail et les principaux fournisseurs
sont reconnus ; ils demandent en général un « mot de passe d'application ».

Plusieurs adresses se séparent par une virgule ou une espace. Les autres services d'Apprise ne sont pas
pris en charge et provoquent une erreur claire au démarrage ; ntfy et les webhooks ont leur propre
configuration, comme dans LoggiFly.

### Secrets

Chaque variable existe aussi avec le suffixe `_FILE`, par exemple
`APPRISE_URL_FILE=/run/secrets/apprise_url`. Les URL n'apparaissent jamais dans les journaux.

### Variables propres au programme

| Variable | Défaut | Rôle |
|---|---|---|
| `CONFIG_PATH` | `/config/config.yaml` | fichier de configuration |
| `DOCKER_HOST` | socket local | hôtes séparés par des virgules, `tcp://hote:2375\|nom` ; certificats TLS dans `/certs` ou `/certs/hote` |
| `STRICT_CONFIG` | `true` | `false` : une erreur de configuration devient un avertissement |
| `LOG_LEVEL` | `INFO` | `DEBUG` pour comprendre pourquoi une ligne ne déclenche rien |
| `HEARTBEAT_INTERVAL` | `60` | secondes entre deux signes de vie, lus par le contrôle de santé de l'image |
| `ENABLE_HEALTHCHECK` | `true` | `false` désactive ce contrôle |
| `LOGGIFLY_MODE` | | `swarm` pour nommer les nœuds dans les notifications |
| `MAX_TRIGGER_WORKERS` | `8` | notifications traitées en parallèle |

### Sécurité

L'accès au socket Docker équivaut à un accès root à l'hôte, même monté en `:ro`. Pour le limiter,
passez par un proxy de socket qui autorise `CONTAINERS`, `EVENTS` et `INFO` (plus `POST` et le
redémarrage si vous utilisez `container_action`).

## Différences avec LoggiFly

**En plus**

- Les lignes écrites entre le démarrage d'un conteneur et sa prise en charge, juste avant son arrêt,
  ou pendant une coupure avec Docker ne sont pas perdues. Un hôte injoignable est réessayé sans fin.
- Un envoi qui échoue est retenté après 5 puis 20 secondes.
- `attach_logfile` prend les lignes *avant* d'exécuter `container_action`.
- `die` signale tout arrêt ; si `crash` est aussi configuré, un code non nul donne `crash`.
- L'événement `create` fonctionne, ainsi que `SWARM_SERVICES` et `SWARM_STACKS` en mode strict.
- Les groupes nommés des regex d'un `all_of` sont disponibles dans les modèles.
- Un webhook peut répondre par n'importe quel code 2xx.
- Un nouveau fichier de configuration invalide est signalé par une notification.

**Autrement**

- La configuration v1 n'est pas lue : suivez d'abord la
  [migration vers la v2](https://clemcer.github.io/LoggiFly/guide/migrate-to-v2).
- Un modèle invalide produit le texte par défaut, et un avertissement au démarrage.
- Un appareil, une priorité ou une adresse e-mail invalide est une erreur au lieu d'être ignoré.
- Les e-mails sont en texte brut, sauf avec `format=html` ou si `message_template` contient du HTML.
- Sans `sound`, Pushover joue le son choisi dans l'application.
- L'indentation des entrées sur plusieurs lignes est conservée.
- Les notifications ntfy n'ont pas d'icône par défaut.
- L'image ne vise que `linux/amd64`.

## Développer

```sh
go test -race ./...
go run . help
```

Les fichiers `testdata/*.json` contiennent les résultats de LoggiFly 2.2.0 et d'Apprise sur plusieurs
centaines de cas ; les tests vérifient que LogAlert donne les mêmes. GitHub ne lance rien de lui-même.
Démarré à la main (onglet Actions), le workflow publie l'image `latest` sur `ghcr.io` ; pousser un
tag `v1.2.3` publie aussi l'image `1.2.3`. Il ne lance pas les tests : passez-les avant, en local.

## Remerciements

LogAlert reprend le format de configuration et les textes de LoggiFly, © 2025 clemcer, licence MIT.
