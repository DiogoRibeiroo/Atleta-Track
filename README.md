# AtletaTrack

**Cronometragem e rastreamento de corridas em tempo real.** Desenhe o percurso no mapa, compartilhe o link, e acompanhe cada atleta se movendo ao vivo — com velocidade, pace e tempo estimado de chegada calculados a partir do GPS do celular.

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.22-00ADD8?logo=go&logoColor=white">
  <img alt="Sem dependências" src="https://img.shields.io/badge/depend%C3%AAncias-0-success">
  <img alt="Frontend" src="https://img.shields.io/badge/frontend-Leaflet%20%2B%20Tailwind-38BDF8">
  <img alt="Tempo real" src="https://img.shields.io/badge/tempo%20real-SSE-orange">
</p>

---

## O que é

AtletaTrack transforma qualquer celular em um transmissor de GPS e qualquer navegador em um painel de cronometragem ao vivo. Foi pensado para corridas de rua, circuitos em parques e treinos em grupo, onde montar uma infraestrutura de cronometragem profissional seria caro ou inviável.

O fluxo é simples:

1. **Organizador** abre o painel, desenha o percurso clicando no mapa e cria a prova.
2. **Atletas** abrem o link compartilhado no celular e tocam em *"Entrar e ligar GPS"*.
3. Ao dar a **largada**, o servidor passa a receber as posições de cada atleta, calcula a telemetria e transmite tudo para todos os painéis abertos — em tempo real, sem recarregar a página.

Para testar sem precisar de pessoas correndo na rua, há **bots** que simulam atletas percorrendo o trajeto em velocidades diferentes.

## Destaques técnicos

- **Zero dependências externas.** Todo o backend usa apenas a biblioteca padrão do Go — incluindo o servidor HTTP, o streaming em tempo real e a geração do certificado TLS.
- **Tempo real com Server-Sent Events (SSE).** Um pub/sub interno transmite atualizações de posição e de estado da prova para todos os clientes conectados, com *heartbeat* para manter a conexão viva.
- **HTTPS automático para GPS no celular.** A API de geolocalização do navegador só funciona em contexto seguro. O servidor **gera um certificado TLS self-signed em memória** (válido para `localhost` e para todos os IPs locais da máquina) no boot — sem arquivos no disco, sem configuração manual — para que o GPS funcione em qualquer aparelho na mesma rede.
- **Telemetria derivada do movimento.** A velocidade é suavizada com uma média móvel exponencial (EWMA) para absorver o ruído do GPS; a partir dela são calculados o *pace* (min/km) e o ETA até a chegada, usando a distância restante ao longo do percurso.
- **Distâncias geográficas com Haversine.** Avanço por *waypoints*, distância total da prova e distância restante são todos calculados sobre a curvatura da Terra.
- **Concorrência segura.** O estado é compartilhado entre as requisições HTTP, as goroutines dos bots e o broadcaster de SSE, protegido por `sync.RWMutex` com granularidade pensada para evitar contenção.

## Stack

| Camada | Tecnologia |
| --- | --- |
| Backend | **Go** (biblioteca padrão: `net/http`, `crypto/tls`, `crypto/x509`, `log/slog`, `sync`) |
| Tempo real | **Server-Sent Events** (pub/sub próprio) |
| Frontend | **HTML + JavaScript** (vanilla, sem framework) |
| Mapa | **Leaflet** + tiles CARTO dark |
| Estilo | **Tailwind CSS** |
| Transporte | **HTTPS** com certificado self-signed gerado em runtime |

## Arquitetura

```
                 ┌──────────────────────────────────────────────┐
   Celular       │                  Servidor Go                  │
 (atleta) ──POST─┼──► /api/athletes/{id}/position                │
  GPS a cada     │            │                                  │
  ~1s            │            ▼                                  │
                 │   Tracker (EWMA, waypoints, Haversine)        │
                 │            │ calcula velocidade/pace/ETA      │
                 │            ▼                                  │
                 │   Registry ──broadcast──► pub/sub SSE         │
                 │                               │               │
 Navegador ◄─────┼────────────  /stream  ◄───────┘               │
 (painel)   SSE  │   recebe posições + estado e atualiza         │
                 │   o mapa (Leaflet) e o placar incrementalmente│
                 └──────────────────────────────────────────────┘
```

O servidor mantém todo o estado em memória, organizado em torno de três tipos:

- **`Registry`** — fonte única de verdade. Guarda as provas, os *trackers* de cada atleta e a lista de clientes SSE inscritos.
- **`Tracker`** — acompanha um atleta: última posição, *waypoint* atual, velocidade suavizada e telemetria. Cada atualização de GPS avança o atleta pelo percurso e recalcula a telemetria.
- **`Race`** — define o percurso (lista de pontos), a cor, o estado (`waiting` / `started` / `finished`) e a distância total.

No frontend, o placar usa **reconciliação de DOM por ID**: cada linha de atleta é criada uma única vez e depois apenas atualizada nos campos que mudaram, em vez de recriar a lista a cada evento. Isso elimina o "piscar" da interface e mantém as animações restritas a quem realmente entra na prova.

## Como rodar

Pré-requisito: **Go 1.22+**.

```bash
# clonar e entrar na pasta
git clone <url-do-repo> && cd AtletaTrack

# subir o servidor
go run .
```

O terminal mostra os endereços de acesso:

```
  AtletaTrack — cronometragem ao vivo
  ─────────────────────────────────────────────────────
  HTTPS pronto · certificado TLS self-signed gerado em memória

  Local      https://localhost:8443
  Rede       https://192.168.0.10:8443
  Redirect   http://:8080 → https://:8443
```

- Abra o endereço **Local** no computador para o painel do organizador.
- Abra o endereço de **Rede** no celular (na mesma rede Wi-Fi) para entrar como atleta.
- Por ser um certificado self-signed, o navegador exibe um aviso de segurança na primeira vez — basta avançar/aceitar para continuar.

> Não há banco de dados nem arquivos de estado: tudo vive em memória e é reiniciado a cada execução.

## API HTTP

| Método | Rota | Descrição |
| --- | --- | --- |
| `GET` | `/api/races` | Lista todas as provas |
| `POST` | `/api/races` | Cria uma prova (`name`, `color`, `path`) |
| `GET` | `/api/races/{id}/athletes` | Lista os atletas de uma prova com telemetria |
| `POST` | `/api/races/{id}/start` | Dá a largada |
| `POST` | `/api/races/{id}/join` | Inscreve um atleta (`name`, `role`) |
| `POST` | `/api/races/{id}/bot` | Adiciona um bot de teste |
| `POST` | `/api/athletes/{id}/position` | Envia uma posição GPS (`latitude`, `longitude`) |
| `GET` | `/stream` | Fluxo SSE de atualizações ao vivo |

## Estrutura do projeto

```
AtletaTrack/
├── main.go      # servidor: domínio, registry, SSE, TLS, handlers HTTP
├── index.html   # painel completo (mapa, desenho de percurso, placar ao vivo)
├── go.mod
└── README.md
```
