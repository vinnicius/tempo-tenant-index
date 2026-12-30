# tempo-tenant-index

[English](README.md)

Consulta de traces espalhados entre tenants do Grafana Tempo, com um índice.

> Protótipo: testado só em laboratório local, com dados gerados.

O `proxy/` recebe um trace ID, descobre em um índice as tenants em que ele aparece e refaz a
consulta no Tempo com todas elas. No Grafana, ele é um data source comum do tipo Tempo.

Só o proxy e o formato do índice são o núcleo do projeto. O que está em `collector/` é um exemplo
de como gravar o índice; qualquer outro meio serve, desde que siga o formato abaixo.

## O proxy

- Busca por trace ID: lê a tenant `index` e repassa a busca com `X-Scope-OrgID: a|b|c`.
- Trace fora do índice, ou índice com erro: procura nas tenants do header `X-Scope-OrgID`, se o
  data source enviar um; senão, nas tenants ativas segundo o próprio índice.
  Um header só com a tenant do índice conta como ausente.
- Demais requisições (busca, TraceQL): passam direto para o Tempo, com o header do data source.
- A resposta traz `X-Trace-Index` (`hit`, `header` ou `list`), que diz de onde vieram as tenants.
- Se um span aponta para um pai que não voltou, a resposta é marcada como possivelmente incompleta
  (veja abaixo). O proxy só avisa: nunca consulta o Tempo de novo por causa disso.

| Variável | Padrão | Uso |
|---|---|---|
| `TEMPO_URL` | obrigatória | Endereço do Tempo |
| `INDEX_TENANT` | `index` | Tenant do índice |
| `LISTEN_ADDR` | `:3201` | Onde o proxy escuta |
| `TENANT_WINDOW` | `24h` | Período em que uma tenant conta como ativa |
| `TENANT_LIST_TTL` | `1m` | De quanto em quanto tempo renovar a lista de tenants |
| `SEARCH_ALL_TENANTS` | `false` | Com `true`, busca e TraceQL sem header usam a lista |
| `TEMPO_AUTHORIZATION` | vazia | Header `Authorization` para listar as tenants, se o Tempo exigir |

Exemplo de data source: `grafana/datasources.yaml`.

### Aviso de trace incompleto

O proxy confere em memória se o pai de cada span está na resposta. Se faltar algum, ele:

- põe um span chamado `missing span`, do serviço `(not found)`, no lugar do pai ausente, com os filhos
  conhecidos abaixo dele
- define `status: PARTIAL` e uma `message` na própria resposta do Tempo
- acrescenta o header `X-Trace-Missing-Parents`, com o número de spans afetados
- registra um aviso no log

A checagem acrescenta cerca de 0,02 ms para 100 spans e 3 ms para 10 mil na nossa medição. Ela só
cobre `/api/v2/traces` em protobuf, que é o que o Grafana pede, até 64 MB por trace. Traces
filtrados com `q` (as opções de filtro desse tipo de consulta) não são conferidos, porque um filtro
deixa pais de fora de propósito.

No Grafana, a mensagem aparece abaixo da consulta no tipo **Trace ID**, que o plugin do data source do
Tempo tem desde a versão 13.4.0 (testamos a 13.5.1). O tipo TraceQL, usado pelos links de trace dos
resultados de busca, não a mostra.

O span aparece nos dois e indica onde está a lacuna. Ele não é um dado real: o intervalo de tempo é
o dos filhos conhecidos, e ele conta no número de spans e de serviços da tela.

Um pai ausente nem sempre é falha do índice: os dados podem ainda estar chegando, ou um serviço no
caminho pode não enviar os spans dele.

**Autorização fica fora do proxy.** Sozinho, ele deixa quem o acessa ler qualquer tenant que esteja
no índice. Uma camada antes dele só controla quem chega ao proxy, porque o proxy troca o
`X-Scope-OrgID` recebido pelas tenants que encontra.

A montagem mais simples é um **data source restrito**: libere o proxy só para quem já pode ver todas
as tenants, como SREs, e mantenha os usuários de cada tenant no data source do Tempo deles. Deixe o
Tempo e o proxy acessíveis só pelo Grafana, pelos Collectors e entre si: o `X-Scope-OrgID` escolhe
uma tenant, não autentica ninguém.

Se quem tem acesso a só algumas tenants também precisar do proxy, isso não basta. Coloque o controle
de acesso por tenant **entre o proxy e o Tempo**, onde o `X-Scope-OrgID` traz a lista completa de
tenants, e não deixe mais nada acessar o Tempo diretamente. Essa camada:

- identifica o usuário pelo header `Authorization`, que o proxy repassa. É o único header de
  identidade enviado quando o proxy lê o índice
- precisa liberar a leitura da tenant `index`. Quem pode lê-la vê por quais tenants um trace passou
- decide se remove da lista as tenants proibidas ou se nega a consulta inteira

O proxy lista as tenants ativas com `TEMPO_AUTHORIZATION`, não com a identidade do usuário. Não
testamos essa montagem no laboratório.

## Caso de uso: muitas tenants, criadas o tempo todo

Este projeto é para ambientes com centenas de tenants que surgem o tempo todo, somem só quando
param de receber dados e não constam de nenhuma lista. O Tempo consulta várias tenants de uma vez, mas exige que quem consulta diga quais.
Aqui isso não dá, por dois motivos:

- **Não há lista.** Uma lista mantida à mão fica velha assim que surge uma tenant, e um trace que
  passa por ela aparece incompleto, sem aviso.
- **Listar todas custa caro.** Nesta faixa, o proxy foi mais rápido que a busca em todas (veja
  "Quando o índice compensa").

O índice resolve os dois: a tenant nova entra nele junto com o primeiro trace que recebe, sem
cadastro. Com poucas tenants e uma lista estável, o índice não compensa: liste todas no data source.

### Sem lista de tenants

Não envie o header `X-Scope-OrgID` no data source. O proxy pergunta ao índice quais tenants
receberam traces nas últimas 24 horas e guarda a resposta por 1 minuto:

| Situação | Resultado |
|---|---|
| Trace no índice | Busca só nas tenants dele |
| Trace fora do índice, ou índice com erro | Busca em todas as tenants ativas |
| Nenhuma tenant na lista | Erro 404, ou 502 se o índice estiver fora do ar |
| Busca por TraceQL | Erro 401 do Tempo; com `SEARCH_ALL_TENANTS=true`, busca em todas as ativas |

Cuidados:

- Uma tenant nova pode levar alguns segundos, mais o tempo de renovação, para entrar na lista. Isso
  só afeta a reserva: a busca de um trace que já está no índice não depende dela.
- Traces antigos fora do índice, de tenants paradas há mais de 24 horas, não são achados.
  Aumente `TENANT_WINDOW` se precisar.
- A TraceQL em centenas de tenants pesa no Tempo a cada busca, por isso vem desligada. O Tempo
  também avalia cada tenant em separado: condições atendidas em tenants diferentes não se somam.
- Com centenas de tenants, o header enviado ao Tempo fica grande. Se houver outro proxy entre os
  dois, confira o limite de tamanho de header dele.

## Formato do índice

Na tenant `index` do próprio Tempo, um span por par (trace, tenant):

- `traceId`: o mesmo do trace original
- atributo de span `index.tenant`: nome da tenant (texto)

Opcionalmente, um span por (trace, tenant, serviço), com o serviço original no atributo de resource
`service.name`. O proxy não o usa; ele serve para buscas (veja "Busca por serviço").

O proxy ignora repetições, então gravar o mesmo par mais de uma vez não altera o resultado, só
ocupa espaço. O Tempo 3.1.2 não elimina essas repetições na leitura, mesmo com o span ID igual.

## Exemplo de gravação: conector do OTel Collector

O conector `tenantindex` recebe uma cópia dos spans e grava cada par uma vez. Defina de onde vem a tenant:

| Origem | No conector | Exemplo completo |
|---|---|---|
| Atributo do resource (padrão) | `tenant_attribute: tenant.id` | `collector.yaml` |
| Header da requisição | `tenant_header: x-scope-orgid` | `collector-header.yaml` |

No modo header, o receiver precisa de `include_metadata: true`. No modo atributo, o conector
`routing` leva cada span à tenant de origem, e cada tenant precisa de uma linha na tabela dele.
Essa tabela fixa serve ao laboratório, não a tenants criadas o tempo todo. O conector `tenantindex`
não depende dela: ele lê a tenant de cada resource, mesmo com várias no mesmo pacote. Para separar
os dados sem uma regra por tenant, o Collector contrib tem o processador
[partitioning](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/main/processor/partitioningprocessor/README.md)
(alpha), que não testamos aqui.

Outras opções: `index_tenant` (padrão `index`) e `cache_size`, quantos registros lembrar (padrão 100 mil).
Falha no índice só vai para o log e não afeta os spans originais. Spans sem tenant ficam fora do
índice e geram um aviso.

### Busca por serviço

Use `index_services: true` no conector para gravar também o `service.name` de cada span. Vem desligado por
padrão. Depois, crie um data source do tipo Tempo que aponte para o proxy com `X-Scope-OrgID: index`:

1. Procure o serviço, por exemplo `{resource.service.name="checkout"}`. A busca passa só pelo índice, não
   por todas as tenants.
2. Clique em um trace ID do resultado. O proxy descobre as tenants dele e abre o trace completo.

Os resultados são registros do índice, então só valem o trace ID e o serviço procurado: o nome é sempre
`index`, e a duração não é a real. Filtros por outros campos, como erro ou duração, não funcionam ali;
abra o trace para ver os detalhes. A busca não acha traces gravados antes de ligar a opção.

O custo é um registro por serviço em cada tenant, em vez de um por tenant, e o `cache_size` precisa
comportar todos. No laboratório, use `INDEX_SERVICES=true` e o data source "Tempo (search the index)".

## Configurar o Tempo para o índice

A tenant `index` recebe um registro de cada trace de todas as tenants. Com o limite padrão de
10 mil traces ativos (`max_traces_per_user`), o Tempo 3.1.2 **descartou 78% dos registros do
teste e respondeu sucesso a quem enviou**. Aumente esse limite para a `index`, como em
`tempo-overrides.yaml`, e acompanhe a métrica `tempo_discarded_spans_total`.

Os limites por tenant substituem os padrões, não se somam: sem definir a taxa ali também, o
Tempo recusou os envios com erro 429.

### Retenção

Guarde a tenant `index` pelo menos por tanto tempo quanto a tenant de maior retenção. Caso contrário,
os registros do índice expiram antes, e o proxy deixa de saber onde estão traces que ainda existem. Com
uma retenção única para todas as tenants, incluindo a `index`, não há nada a configurar.

Para definir só a da `index`, use `compaction.block_retention` em `tempo-overrides.yaml`. Sem isso, o
Tempo usa o `block_retention` global.

## Quando o índice compensa

`bench_proxy.py`, com 500 tenants, 262 mil spans e traces em 3 tenants. Tempo por busca, já com os
dados em blocos completos, uma busca por vez (mediana / p95 em ms):

| Tenants listadas | Buscar em todas | Proxy com índice |
|---|---|---|
| 5 | 6 / 9 | 13 / 15 |
| 50 | 11 / 22 | 13 / 15 |
| 100 | 16 / 25 | 13 / 17 |
| 250 | 31 / 48 | 13 / 16 |
| 500 | 65 / 103 | 13 / 15 |

O proxy custa uma busca a mais e fica estável; a busca em todas cresce com o número de tenants.
Com 500, ela usou cerca de 7 vezes mais CPU do Tempo (264 contra 36 ms por busca).
É uma máquina só, com 4 CPUs, disco local e poucos dados: use a tendência, não os valores.

## Rodar o laboratório

Tempo 3.1.2, Collector 0.167.0 e Grafana 13.4.1. Requer Docker e Python 3, sem pacotes extras.

```
docker compose up -d --build
python3 check.py                  # gera 21 traces e confere índice e proxy
python3 show_trace.py <trace_id>  # mostra as tenants e a árvore do trace
python3 bench_proxy.py            # medição, em um laboratório recém-criado (cerca de 2 min)
docker compose down -v            # apaga o laboratório e os dados dele
```

Para testar o modo header, comece com o laboratório parado:

```
export COLLECTOR_CONFIG=collector-header.yaml TENANT_VIA=header
```

Para testar a busca por serviço, também com o laboratório parado, use `export INDEX_SERVICES=true`.

Grafana: http://127.0.0.1:3000, administrador sem senha, só para uso local. Em Explore, escolha
"Tempo (with index)" e cole um trace ID na aba Trace ID.

Testes unitários: `go test -race ./...` em `proxy/` e em `collector/tenantindexconnector/`.

## Limites conhecidos

- Se o índice tiver só parte das tenants de um trace, a consulta devolve só essa parte. O proxy avisa
  quando falta o pai de um span, mas uma folha ausente não deixa pista e passa despercebida. É uma
  escolha: o objetivo é uma visão rápida do trace, não a garantia de que ele está completo. Procurar em
  todas as tenants para preencher as lacunas anularia esse ganho. Se uma investigação precisar dos
  spans que faltam, procure-os depois com uma consulta mais cuidadosa, listando as tenants direto no Tempo.
- O proxy não distingue um span expirado de um ausente: depois que o Tempo apaga um bloco, a resposta é
  a mesma de um span que nunca existiu. Se as tenants tiverem retenções diferentes, o índice pode apontar
  para uma tenant cujos spans já expiraram. O trace então volta sem essa parte, e o aviso, quando há, é
  o mesmo de qualquer pai ausente.
- Abrir um trace que já expirou também no índice, por um link antigo, por exemplo, aciona a reserva: uma
  busca nas tenants do header ou em todas as ativas, que é a cara e em geral não acha nada.
- Logo após uma carga grande, o Tempo pode deixar de achar por instantes um trace que já achava
  (vimos isso por cerca de 1 a 2 s, com 50 mil traces). No índice, o proxy cai na
  reserva. Nos dados, qualquer consulta ao Tempo está sujeita a isso.
- O índice resolve a busca por trace ID e, opcionalmente, por serviço. Buscas por outros campos não
  passam por ele.
- O proxy não atende o streaming (gRPC) do Tempo; ele está desligado nos data sources.
- No exemplo do Collector, a memória de pares é de cada instância: reiniciar ou ter réplicas gera
  repetições. Se um envio ao índice falhar depois de entrar na fila e esgotar as tentativas, o par
  fica fora do índice até sair da memória.
- Cada par custa cerca de 128 bytes recebidos pelo Tempo, antes da compressão. Não medimos
  retenção, buscas simultâneas nem armazenamento em nuvem.

## Licença

Apache 2.0. Veja [LICENSE](LICENSE).
