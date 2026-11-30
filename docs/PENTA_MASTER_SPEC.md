# MASTER PROMPT V2 — PENTA
## Autonomous Infrastructure Security & Intelligence Framework

**Project:** PENTA  
**Language:** Go  
**Primary OS:** Arch Linux  
**Additional OS:** Kali Linux, Debian, Ubuntu, Fedora  
**Interface:** CLI + TUI + Local Web Dashboard  
**Architecture:** Modular, Profile-Driven, Plugin-Based  
**Database:** SQLite  
**Primary Goal:** Automated Authorized Infrastructure Security Assessment, Discovery, Analysis and Visualization.

---

# 1. PROJECT VISION

Разработать PENTA — полноценную модульную платформу автоматизированного аудита информационной безопасности.

PENTA не должен быть простой оболочкой над Nmap или набором команд.

Это самостоятельная система, которая умеет:

- Автоматически определять тип инфраструктуры.
- Определять используемые технологии.
- Обнаруживать сетевые сервисы.
- Обнаруживать VPN и Proxy-инфраструктуру.
- Определять панели управления.
- Выбирать подходящие профили аудита.
- Формировать индивидуальный план проверок.
- Автоматически выбирать необходимые инструменты.
- Управлять внешними утилитами.
- Выполнять проверки в правильной последовательности.
- Анализировать и сопоставлять результаты.
- Обнаруживать потенциальные проблемы безопасности.
- Собирать доказательства.
- Создавать заметки и связи между объектами.
- Автоматически строить интерактивные графы инфраструктуры.
- Создавать профессиональные отчёты.
- Сравнивать результаты предыдущих аудитов.

Главный принцип:

**Пользователь должен иметь возможность запустить одну команду, указать цель и получить максимально автоматизированный аудит, даже если он не знает устройство проверяемой инфраструктуры.**

PENTA должен быть удобен как для начинающего специалиста, так и для профессионального пентестера.

# 2. ТЕХНОЛОГИЧЕСКИЙ СТЕК

| Компонент | Технология |
|---|---|
| Core | Go |
| CLI | Cobra |
| TUI | Bubble Tea |
| TUI Styling | Lip Gloss |
| Configuration | YAML |
| Database | SQLite |
| Logging | slog |
| Concurrency | Goroutines + Worker Pool |
| Frontend | TypeScript |
| Local Dashboard | Embedded Web Application |
| Graph Engine | Sigma.js + Graphology |
| Visualization | Interactive Graph |
| Reports | Markdown / HTML / JSON / SARIF |
| Build | Go Build |
| Distribution | Single Binary |
| Installation | Arch PKGBUILD + Install Script |

Использовать Go как основной язык.

Frontend разрешается писать на TypeScript. Собранные frontend-ресурсы должны встраиваться в бинарник Go через go:embed.

Dashboard не должен требовать внешних CDN или постоянного доступа к интернету.

# 3. AUTO-DETECT ENGINE

Это главная функция PENTA.

При обычном запуске:

    penta

Показывать:

    PENTA SECURITY FRAMEWORK

    [1] AUTO-DETECT INFRASTRUCTURE
    [2] SELECT PROFILE MANUALLY
    [3] FULL INFRASTRUCTURE AUDIT
    [4] RESUME PREVIOUS AUDIT
    [5] OPEN LOCAL DASHBOARD
    [6] MANAGE TOOLS
    [7] SETTINGS

    Select:

По умолчанию рекомендовать AUTO-DETECT.

## 3.1. Принимаемые цели

- Domain.
- URL.
- IPv4.
- IPv6.
- CIDR.
- Список IP.
- Список доменов.
- Локальная машина.
- Локальный интерфейс.
- Файл конфигурации.
- Несколько целей одновременно.

## 3.2. Алгоритм определения

Последовательность:

1. Input Parser.
2. Target Normalization.
3. Scope Validation.
4. Passive Reconnaissance.
5. DNS Fingerprinting.
6. WHOIS.
7. Certificate Discovery.
8. TLS Fingerprinting.
9. HTTP Fingerprinting.
10. Web Technology Detection.
11. Network Service Identification.
12. VPN / Proxy Identification.
13. Management Panel Identification.
14. Infrastructure Classification.
15. Confidence Calculation.
16. Profile Recommendation.
17. Questionnaire.
18. Audit Plan Generation.

Пассивное определение выполнять первым.

Активные проверки разрешать только после подтверждения Scope.

## 3.3. Confidence System

Каждое определение должно иметь:

- Technology.
- Confidence.
- Evidence.
- Source.
- Timestamp.
- Detection Method.
- Limitations.

Пример:

    INFRASTRUCTURE DETECTION

    Target: example.org

    [HIGH] HTTPS Website       98%
    [HIGH] Nginx                94%
    [MED]  Reverse Proxy        82%
    [MED]  CDN                  76%
    [LOW]  Backend Framework   35%
    [UNKNOWN] Database
    [UNKNOWN] VPN

    Evidence:
    - HTTP response
    - TLS certificate
    - DNS records
    - Technology fingerprint

Не выдавать предположение за установленный факт.

# 4. LOCAL INFRASTRUCTURE DISCOVERY

Реализовать отдельный механизм локального определения конфигурации.

Если PENTA запущен непосредственно на проверяемом сервере, он должен уметь обнаруживать:

- ОС.
- Kernel.
- Архитектуру.
- Установленные пакеты.
- Systemd Services.
- Активные процессы.
- Сетевые интерфейсы.
- IP-адреса.
- Routing Tables.
- Listening Ports.
- Firewall.
- Docker.
- Podman.
- Kubernetes.
- VPN.
- Proxy Services.
- Database Services.
- Web Servers.
- Reverse Proxies.
- Installed Management Panels.
- Конфигурационные файлы.
- Системы аутентификации.
- Журналы безопасности.

Режимы:

    LOCAL INVENTORY
    LOCAL CONFIGURATION AUDIT
    LOCAL SECURITY AUDIT

Не читать пользовательские документы и конфиденциальные данные.

Для конфигурационных файлов использовать allowlist, read-only доступ и автоматическое удаление секретов из результатов.

# 5. PROFILE LIBRARY

Реализовать следующие категории профилей.

## A. WEB INFRASTRUCTURE

1. HTTPS Landing.
2. HTTP Website.
3. Static Website.
4. Dynamic Website.
5. SPA.
6. SSR.
7. WordPress.
8. Drupal.
9. Joomla.
10. Generic CMS.
11. E-commerce.
12. Web Application.
13. Reverse Proxy.
14. Load Balancer.
15. Nginx.
16. Apache.
17. IIS.

## B. API INFRASTRUCTURE

18. REST API.
19. GraphQL API.
20. SOAP API.
21. Multi-Tenant API.
22. SaaS.
23. Microservices.
24. API Gateway.
25. Webhooks.
26. OAuth / OIDC.
27. SAML / SSO.
28. WebSocket.
29. Authentication API.

## C. SERVER INFRASTRUCTURE

30. Linux VPS.
31. Windows Server.
32. Arch Linux Server.
33. Ubuntu Server.
34. Debian Server.
35. Rocky Linux.
36. CentOS.
37. SSH.
38. RDP.
39. FTP.
40. File Server.
41. NAS.
42. Backup Server.
43. Application Server.
44. Reverse Proxy Server.
45. Load Balancer.

## D. VPN INFRASTRUCTURE

46. WireGuard.
47. AmneziaWG.
48. OpenVPN.
49. IPsec.
50. SoftEther.
51. Site-to-Site VPN.
52. Remote Access VPN.
53. Enterprise VPN.
54. VPN Gateway.
55. VPN + VPS.
56. Headscale.
57. Tailscale.
58. Netmaker.
59. Firezone.
60. Pritunl.
61. OpenVPN Access Server.
62. Outline VPN.

## E. PROXY & TUNNEL INFRASTRUCTURE

63. Xray-core.
64. sing-box.
65. Hysteria.
66. Hysteria 2.
67. Shadowsocks.
68. VLESS.
69. VMess.
70. Trojan.
71. REALITY.
72. TUIC.
73. SOCKS Proxy.
74. HTTP Proxy.
75. Reverse Tunnel.
76. TCP Tunnel.
77. UDP Tunnel.
78. MTProto Proxy.
79. Multi-Protocol Proxy.
80. Proxy Gateway.

## F. PROXY / VPN MANAGEMENT PANELS

81. 3x-ui.
82. X-UI.
83. Marzban.
84. Remnawave.
85. Hiddify Manager.
86. S-UI.
87. 1S-UI.
88. wg-easy.
89. Firezone.
90. Netmaker Management.
91. Headscale Management.
92. Pritunl Management.
93. OpenVPN Access Server.
94. Outline Manager.
95. Generic VPN Management Panel.
96. Generic Xray Management Panel.
97. Generic sing-box Management Panel.

Не считать все перечисленные панели одинаковыми продуктами: классифицировать их по назначению, используемому proxy core и способу управления.

## G. DNS INFRASTRUCTURE

98. Authoritative DNS.
99. Recursive DNS.
100. Primary DNS.
101. Secondary DNS.
102. Split-Horizon DNS.
103. DNS Forwarder.
104. DNSSEC.
105. DoH.
106. DoT.
107. Enterprise DNS.
108. DNS Hosting.

## H. MAIL INFRASTRUCTURE

109. SMTP.
110. IMAP.
111. POP3.
112. Mail Gateway.
113. Mail Server.
114. Enterprise Mail.
115. Mail Authentication.

## I. DATABASE INFRASTRUCTURE

116. PostgreSQL.
117. MySQL.
118. MariaDB.
119. Microsoft SQL Server.
120. Oracle.
121. MongoDB.
122. Redis.
123. Elasticsearch.
124. OpenSearch.
125. Cassandra.
126. ClickHouse.
127. SQLite Application Audit.
128. Database Cluster.
129. Database Replication.

## J. NETWORK INFRASTRUCTURE

130. Internal LAN.
131. External Perimeter.
132. Corporate Network.
133. Multi-Site Network.
134. Router.
135. Firewall.
136. Switch.
137. VLAN.
138. SD-WAN.
139. Network Gateway.
140. Network Segmentation.
141. Wi-Fi.
142. Guest Wi-Fi.
143. Enterprise Wireless.
144. IoT Network.
145. Printer Network.
146. Camera Network.
147. VoIP.
148. NAC.

## K. IDENTITY INFRASTRUCTURE

149. Active Directory.
150. Microsoft Entra ID.
151. LDAP.
152. Kerberos.
153. AD CS.
154. PKI.
155. Identity Provider.
156. SSO.
157. MFA.
158. PAM.

## L. CLOUD INFRASTRUCTURE

159. AWS.
160. Azure.
161. Google Cloud.
162. Hybrid Cloud.
163. Multi-Cloud.
164. Serverless.
165. Cloud Storage.
166. Cloud IAM.
167. Cloud Network.
168. Cloud Database.

## M. CONTAINERS & DEVOPS

169. Docker.
170. Docker Compose.
171. Kubernetes.
172. Helm.
173. Container Registry.
174. CI/CD.
175. GitHub Actions.
176. GitLab CI.
177. Jenkins.
178. Terraform.
179. Ansible.
180. Infrastructure as Code.

## N. SPECIALIZED INFRASTRUCTURE

181. IoT.
182. OT / ICS.
183. Industrial Network.
184. CCTV.
185. Virtualization.
186. VMware.
187. Proxmox.
188. Hyper-V.
189. VDI.
190. Monitoring.
191. Logging.
192. Backup Infrastructure.
193. Data Center.
194. Enterprise Infrastructure.
195. Small Business.
196. Startup Infrastructure.
197. Hybrid Infrastructure.
198. DMZ.
199. Full External Audit.
200. Full Internal Audit.
201. Custom Multi-Profile Audit.

Все профили должны быть независимыми YAML-описаниями.

# 6. SPECIALIZED PROXY & VPN INTELLIGENCE

Создать самостоятельную подсистему:

    ProxyVPN Intelligence Engine

Её задача — обнаруживать и инвентаризировать VPN/Proxy-сервисы, панели управления и соответствующие компоненты.

## 6.1. Management Panel Detection

Обнаруживать следующие панели:

- 3x-ui / 3X-UI.
- X-UI.
- Marzban.
- Remnawave.
- Hiddify Manager.
- S-UI.
- 1S-UI.
- wg-easy.
- Firezone.
- Netmaker.
- Headscale.
- Pritunl.
- OpenVPN Access Server.
- Outline Manager.
- Другие панели через расширяемый fingerprint registry.

Для каждой панели поддержать:

- Product Name.
- Version, если доступна.
- Detection Confidence.
- Web Interface.
- TLS Status.
- Exposure Status.
- Authentication Requirement.
- API Presence.
- Management Plane.
- Associated Core.
- Associated Database.
- Associated Services.
- Evidence.

## 6.2. Методы обнаружения

Использовать несколько независимых источников.

REMOTE:

- HTTP Metadata.
- TLS Certificates.
- Passive Service Fingerprinting.
- Known Product Metadata.
- Разрешённые низкоинтенсивные HTTP-проверки.
- Публично доступная документация интерфейса.
- DNS и инфраструктурные связи.

LOCAL:

- Systemd Units.
- Process Names.
- Binary Metadata.
- Installed Packages.
- Docker Containers.
- Docker Compose Metadata.
- Container Labels.
- Listening Services.
- Known Configuration Locations.
- Application Metadata.
- Local Database Type.
- Version Information.

AUTHENTICATED:

- Read-Only API.
- Пользовательские API Tokens.
- Read-Only Configuration Audit.
- Инвентаризация панелей и узлов.

Никогда не выполнять подбор логинов и паролей, перебор административных путей, эксплуатацию панели или попытки получить несанкционированный доступ.

## 6.3. Xray-Core Audit

Поддержать инвентаризацию:

- Xray Version.
- Service Status.
- Process.
- Inbounds Metadata.
- Outbounds Metadata.
- Listening Ports.
- Transport Types.
- TLS Configuration.
- REALITY Metadata.
- Routing Configuration.
- DNS Configuration.
- Logging Configuration.
- API Exposure.
- Firewall Relationships.

Обнаруживать поддерживаемые протоколы и транспорты:

- VLESS.
- VMess.
- Trojan.
- Shadowsocks.
- SOCKS.
- HTTP.
- REALITY.
- WebSocket.
- gRPC.
- XHTTP.
- TCP.
- UDP.
- TUN.
- Tunnel.

Не экспортировать UUID, private keys, passwords, client credentials и subscription URLs.

## 6.4. Hysteria / Hysteria 2 Audit

Обнаруживать:

- Hysteria Binary.
- Version.
- Running Service.
- Listening UDP Socket.
- QUIC-related Configuration.
- TLS Configuration.
- Certificate Metadata.
- Authentication Method Metadata.
- Firewall Rules.
- Configuration Permissions.
- Service Exposure.
- Reverse Proxy Relationships.

Проверять:

- TLS Configuration.
- Certificate Expiration.
- Authentication Configuration.
- Access Restrictions.
- Logging.
- Firewall.
- Service Version.
- Configuration Permissions.

Учитывать, что Hysteria использует QUIC и может имитировать HTTP/3. Поэтому удалённая идентификация протокола не всегда достоверна.

Не делать вывод о наличии Hysteria только по открытому UDP-порту.

## 6.5. AmneziaWG Audit

Отдельный модуль:

    amneziawg-audit

Проверять:

- Installed Components.
- Service Status.
- Version.
- Network Interfaces.
- Interface Configuration Metadata.
- Firewall.
- UDP Listener.
- Routing.
- MTU.
- Persistent Keepalive Metadata.
- Allowed IP Ranges.
- Configuration File Permissions.
- Systemd Units.
- Container Deployment.

Не сохранять:
- Private Keys.
- Peer Secrets.
- Credentials.
- Full Connection Configurations.

Важно: AmneziaWG использует механизмы обфускации WireGuard, поэтому удалённое пассивное определение протокола может быть ненадёжным.

Для достоверной идентификации предпочитать локальную инвентаризацию и разрешённые read-only источники.

Не реализовывать обход DPI, маскировку сканера или активное исследование чужого VPN-трафика.

## 6.6. sing-box Audit

Проверять:

- Version.
- Service.
- Inbounds.
- Outbounds.
- DNS.
- Routing.
- TLS.
- TUN.
- Network Interfaces.
- Firewall.
- Configuration Permissions.
- Exposed Management APIs.

## 6.7. VPN / Proxy Panel Security Audit

Для всех поддерживаемых панелей проверять:

- Exposed Management Interface.
- HTTPS.
- TLS Certificate.
- Secure Cookies.
- Session Configuration.
- Authentication Configuration.
- MFA Support and Configuration, если доступна.
- Admin Access Restrictions.
- API Exposure.
- CORS Configuration.
- Debug Mode.
- Software Version.
- Known Vulnerability Matching.
- Database Permissions.
- Backup Configuration.
- Log Security.
- Reverse Proxy Configuration.
- Firewall.
- Service Binding.
- Administrative Interface Exposure.

Если панель поддерживает PostgreSQL или SQLite, определять используемую БД и проверять её безопасную конфигурацию.

Не получать клиентские подписки, пользовательские конфигурации, UUID, токены или секреты.

## 6.8. ProxyVPN Report

Создавать отдельный отчёт:

    PROXY & VPN SECURITY REPORT

    Detected Panels:
    Detected Cores:
    Detected Protocols:
    Detected Nodes:
    Management Interfaces:
    TLS Status:
    Exposed Services:
    Configuration Findings:
    Database Findings:
    Firewall Findings:
    Recommendations:

# 7. POSTGRESQL SECURITY AUDIT

PostgreSQL — самостоятельный профиль первого класса.

Поддержать:

- External Audit.
- Authenticated Read-Only Audit.
- Local Configuration Audit.

Проверки:

- PostgreSQL Version.
- Supported Version Status.
- listen_addresses.
- Port.
- SSL.
- TLS Minimum Version.
- pg_hba.conf.
- Authentication Methods.
- SCRAM-SHA-256.
- MD5.
- Trust Authentication.
- Roles.
- SUPERUSER.
- CREATEROLE.
- CREATEDB.
- REPLICATION.
- LOGIN.
- CONNECT.
- Schema Permissions.
- Public Schema.
- Default Privileges.
- Database Ownership.
- Extensions.
- Logging.
- Connection Limits.
- Replication.
- WAL Configuration.
- Backup Configuration.
- Firewall.
- Remote Exposure.

Не изменять структуру БД, не удалять данные и не выполнять запись.

Не читать содержимое пользовательских таблиц.

Использовать системные каталоги и минимально необходимые метаданные.

Сохранять только безопасную информацию.

# 8. QUESTIONNAIRE ENGINE

После определения инфраструктуры показывать короткий адаптивный опросник.

Пример:

    DETECTED: VPS + VPN

    Operating System:
    [1] Ubuntu
    [2] Debian
    [3] Arch
    [4] Rocky
    [5] Unknown

    VPN:
    [1] WireGuard
    [2] AmneziaWG
    [3] OpenVPN
    [4] IPsec
    [5] Xray
    [6] Hysteria
    [7] Unknown

    Access:
    [1] External
    [2] Authenticated
    [3] Administrator

    Configuration Access:
    [Y] Yes
    [N] No
    [?] Unknown

Поддержать:

- Unknown.
- Skip.
- Back.
- Multi-select.
- Default Answers.
- Saved Answers.
- Non-Interactive Mode.

Не задавать вопросы, на которые PENTA уже получил достоверный ответ.

# 9. MODULE ENGINE

Создать единый Module Registry.

Категории модулей:

- DNS Enumeration.
- WHOIS.
- Certificate Discovery.
- Subdomain Enumeration.
- Host Discovery.
- Port Discovery.
- Service Detection.
- OS Fingerprinting.
- TLS Audit.
- HTTP Analysis.
- Technology Detection.
- Web Crawling.
- API Discovery.
- Authentication Audit.
- Authorization Audit.
- SSH Audit.
- SMB Audit.
- SNMP Audit.
- RDP Audit.
- LDAP Audit.
- Active Directory Audit.
- VPN Audit.
- Proxy Panel Audit.
- Xray Audit.
- Hysteria Audit.
- AmneziaWG Audit.
- sing-box Audit.
- PostgreSQL Audit.
- MySQL Audit.
- Redis Audit.
- Docker Audit.
- Kubernetes Audit.
- Cloud Audit.
- Linux Hardening.
- Windows Configuration Audit.
- Network Segmentation.
- Wireless Audit.
- Traffic Analysis.
- Vulnerability Assessment.
- Evidence Collection.
- Report Generation.

Каждый модуль должен иметь:

- ID.
- Version.
- Description.
- Dependencies.
- Applicable Profiles.
- Required Tools.
- Permissions.
- Risk Level.
- Active / Passive Classification.
- Timeout.
- Rate Limit.
- Input Schema.
- Output Schema.
- Error Handling.
- Documentation.

# 10. MODULE SELECTION

После опросника отображать персональный план:

    AUDIT PLAN

    [✓] DNS Enumeration
    [✓] TLS Audit
    [✓] HTTP Analysis
    [✓] Technology Detection
    [✓] Port Discovery
    [✓] Service Detection
    [✓] Proxy Detection
    [ ] Web Crawling
    [ ] Vulnerability Assessment
    [ ] Authenticated Audit

    [A] Select Recommended
    [M] Manual Selection
    [S] Skip Optional

Пользователь должен иметь возможность включать и исключать модули.

# 11. CLI INTERFACE

Команды:

    penta
    penta scan
    penta detect
    penta profiles
    penta modules
    penta tools
    penta setup
    penta doctor
    penta report
    penta resume
    penta compare
    penta config
    penta scope
    penta graph
    penta notes
    penta ui
    penta update
    penta version

Основные флаги:

    -t, --target
    -p, --profile
    -m, --modules
    -x, --exclude
    -o, --output
    -s, --scope
    -v, --verbose
    -q, --quiet

Дополнительные:

    --auto
    --passive
    --safe
    --preset
    --dry-run
    --resume
    --compare
    --format
    --threads
    --rate
    --timeout
    --ports
    --exclude-hosts
    --exclude-ports
    --local
    --authenticated
    --offline
    --no-color
    --json
    --config
    --authorization-file
    --ack-authorized

Примеры:

    penta

    penta detect -t https://example.org

    penta scan -p https-landing \
      -t https://example.org \
      --preset safe

    penta scan -p postgresql \
      -t 192.168.1.20 \
      --modules postgres,tls,ports

    penta scan -p proxy-vpn \
      --scope scope.yaml \
      --modules panels,xray,hysteria,amneziawg

    penta scan -p enterprise \
      --scope scope.yaml \
      --dry-run

    penta graph

    penta ui

    penta report --format html

# 12. TOOL MANAGER

PENTA должен самостоятельно управлять внешними инструментами.

Команды:

    penta setup --preset core
    penta setup --preset full
    penta setup --profile web
    penta setup --profile enterprise

    penta tools list
    penta tools status
    penta tools install nmap
    penta tools update
    penta doctor

## Tool Registry

DNS / Recon:
- Dig.
- WHOIS.
- DNSx.
- Subfinder.
- Amass.
- ARP-scan.

Network:
- Nmap.
- Netcat.
- Bettercap.
- Wireshark.
- TShark.

Web:
- httpx.
- Katana.
- Gobuster.
- WhatWeb.
- OWASP ZAP.
- Nuclei.
- testssl.sh.

Vulnerability:
- Greenbone / OpenVAS.
- Trivy.
- Lynis.
- Nikto.

Proxy / VPN:
- Xray-core.
- sing-box.
- Hysteria.
- WireGuard Tools.
- AmneziaWG Tools.
- OpenVPN Tools.

Database:
- PostgreSQL Client.
- MySQL Client.
- Redis CLI.
- MongoDB Database Tools.

Windows / AD:
- BloodHound CE.
- PingCastle.
- Purple Knight.

Cloud / DevOps:
- Prowler.
- kube-bench.
- Trivy.
- Checkov.

Wireless:
- Kismet.
- Aircrack-ng.
- Wireshark.

## Installation Presets

CORE:
Базовые инструменты.

WEB:
Всё необходимое для веб-аудита.

NETWORK:
Сетевые инструменты.

SERVER:
Аудит серверов.

DATABASE:
Аудит БД.

PROXY:
Proxy, VPN и панели управления.

CLOUD:
Cloud, Containers, Kubernetes, IaC.

ENTERPRISE:
Расширенный набор.

FULL:
Все совместимые инструменты.

Требования:

- Определять ОС.
- Определять архитектуру.
- Проверять свободное место.
- Оценивать размер установки.
- Проверять зависимости.
- Загружать официальные релизы.
- Проверять SHA256.
- Проверять подписи, если доступны.
- Регистрировать версии.
- Проверять работоспособность.
- Создавать Installation Report.

Устанавливать инструменты преимущественно в:

    ~/.local/share/penta/tools/

Не выполнять полное обновление системы автоматически.

Для Arch Linux не использовать небезопасное частичное обновление через pacman -Sy.

Если инструмент требует отдельной лицензии, регистрации, Docker, большого объёма RAM или диска, предупреждать пользователя.

Не обещать, что абсолютно все сторонние программы могут быть установлены одной командой без дополнительных условий.

# 13. SCOPE ENGINE

Центральная система ограничения действий.

Поддержать:

- Domains.
- IPs.
- CIDRs.
- Exclusions.
- Allowed Ports.
- Allowed Methods.
- Time Windows.
- Maximum Rate.
- Maximum Concurrency.
- Maximum Hosts.
- Allowed Categories.
- Authorization Expiration.

Пример:

    engagement:
      name: infrastructure-audit
      authorized: true

    targets:
      domains:
        - example.org
      ips:
        - 192.168.1.10
      cidrs:
        - 192.168.1.0/24

    exclusions:
      ips:
        - 192.168.1.254

    policy:
      passive: true
      active_scanning: true
      exploitation: false
      dos: false
      credential_attacks: false

      max_rate: 5
      max_concurrency: 3

Проверять Scope перед каждым модулем.

Учитывать DNS Resolution, CNAME, Redirects, CDN, Shared Hosting и DNS Rebinding.

Не сканировать общие IP-адреса CDN или хостинга без отдельного разрешения.

# 14. SCAN PRESETS

PASSIVE:
- DNS.
- WHOIS.
- Certificate Transparency.
- Public Metadata.
- Passive Fingerprinting.

SAFE:
- PASSIVE.
- Разрешённые проверки доступности.
- TLS.
- HTTP Headers.
- Service Inventory.
- Безопасные конфигурационные проверки.

STANDARD:
- SAFE.
- Дополнительная инвентаризация.
- Разрешённое Crawling.
- Проверки известных уязвимостей безопасными шаблонами.

DEEP:
- Расширенные согласованные проверки.
- Дополнительный анализ конфигураций.
- Authenticated Audit.
- Подробная инвентаризация.

DEEP не включает автоматически эксплуатацию или разрушительные действия.

# 15. SCANNER ENGINE

Реализовать:

- Worker Pool.
- Goroutines.
- Context Cancellation.
- Timeouts.
- Retry Policy.
- Rate Limiting.
- Concurrency Control.
- Task Dependencies.
- Task Queue.
- Progress Reporting.
- Error Recovery.
- Resume Support.
- Resource Monitoring.

Пример:

    DNS Enumeration       DONE
    TLS Audit             DONE
    HTTP Analysis         RUNNING
    Port Discovery        QUEUED
    Service Detection     WAITING
    Vulnerability Scan    WAITING

Независимые модули должны продолжать работу при ошибке другого модуля.

# 16. KNOWLEDGE GRAPH & VISUAL WORKSPACE

Создать отдельную большую подсистему:

    PENTA KNOWLEDGE GRAPH

Это интерактивная система визуализации инфраструктуры, результатов аудита, заметок, связей и доказательств.

Она должна работать локально в браузере пользователя.

Команды:

    penta ui
    penta graph
    penta notes

Адрес по умолчанию:

    http://127.0.0.1:<local-port>

Dashboard по умолчанию должен быть доступен только через localhost.

Не открывать панель на 0.0.0.0 без отдельного явного разрешения и настройки защиты.

## 16.1. Главная страница

Создать интерфейс с разделами:

    PENTA DASHBOARD

    [1] Overview
    [2] Infrastructure Map
    [3] Knowledge Graph
    [4] Network Topology
    [5] Findings Map
    [6] Notes
    [7] Evidence
    [8] Scan History
    [9] Reports
    [10] Settings

Главный экран должен показывать:

- Количество активов.
- Количество доменов.
- Количество IP.
- Количество хостов.
- Количество сервисов.
- Количество обнаруженных панелей.
- Количество VPN / Proxy Nodes.
- Количество уязвимостей.
- Количество заметок.
- Последние события.
- Последние аудиты.
- Общий статус проекта.

## 16.2. Interactive Graph

Использовать Sigma.js + Graphology или другой подходящий графовый движок.

Требования:

- Zoom.
- Pan.
- Drag Nodes.
- Search.
- Filtering.
- Node Highlighting.
- Edge Highlighting.
- Clustering.
- Grouping.
- Dynamic Layout.
- Neighborhood View.
- Path Exploration.
- Minimap.
- Node Details.
- Edge Details.
- Live Updates.
- Graph Export.

Граф должен поддерживать большие наборы объектов без чрезмерного потребления памяти.

## 16.3. Типы узлов

Создать следующие типы:

NETWORK:
- Network.
- Subnet.
- Router.
- Firewall.
- VLAN.
- Host.
- Server.
- Workstation.

DNS:
- Domain.
- Subdomain.
- IP Address.
- DNS Server.
- Certificate.

WEB:
- Website.
- Application.
- API.
- Endpoint.
- Reverse Proxy.
- Load Balancer.

SERVICES:
- Port.
- Service.
- Process.
- Container.
- Database.
- Message Broker.

PROXY / VPN:
- VPN Server.
- Proxy Server.
- Proxy Panel.
- Xray Core.
- sing-box.
- Hysteria.
- AmneziaWG.
- WireGuard.
- VPN Node.
- Tunnel.

DATABASE:
- PostgreSQL.
- MySQL.
- Redis.
- MongoDB.
- Database Cluster.

SECURITY:
- Finding.
- Vulnerability.
- Risk.
- Evidence.
- Recommendation.
- Remediation Task.

KNOWLEDGE:
- Note.
- Document.
- Tag.
- Reference.
- Project.
- Audit Session.

## 16.4. Типы связей

- RESOLVES_TO.
- HOSTED_ON.
- RUNS.
- EXPOSES.
- CONNECTS_TO.
- MANAGED_BY.
- DEPENDS_ON.
- USES_PROTOCOL.
- TERMINATES_TLS.
- REVERSE_PROXIED_BY.
- ROUTES_TO.
- ASSOCIATED_WITH.
- FOUND_BY.
- EVIDENCED_BY.
- DOCUMENTED_IN.
- RELATED_TO.
- FIXED_BY.
- AFFECTS.
- BELONGS_TO_SCOPE.

Каждая связь должна иметь источник, время обнаружения и уровень достоверности.

## 16.5. Автоматическое построение графа

Граф должен строиться автоматически из:

- DNS Results.
- WHOIS.
- Nmap.
- httpx.
- Subfinder.
- Katana.
- Nuclei.
- TLS Audits.
- Database Audits.
- ProxyVPN Intelligence.
- Local Inventory.
- Docker Inventory.
- Kubernetes Inventory.
- Findings.
- Evidence.
- Markdown Notes.
- User-Defined Relationships.

Не создавать связи, для которых нет доказательств или явного пользовательского подтверждения.

Предположительные связи визуально отличать от подтверждённых.

## 16.6. Infrastructure Map

Отдельное представление инфраструктуры.

Пример:

    DOMAIN
       |
       v
    DNS PROVIDER
       |
       v
    IP ADDRESS
       |
       v
    SERVER
       |
       +---- NGINX
       |
       +---- 3X-UI PANEL
       |
       +---- XRAY CORE
       |
       +---- HYSTERIA
       |
       +---- POSTGRESQL
       |
       +---- VPN INTERFACE

Это пример логической визуализации, а не заранее предполагаемая структура.

Граф строится только по фактически полученным данным.

## 16.7. Notes System

Создать полноценную систему заметок.

Возможности:

- Markdown Editor.
- Автосохранение.
- Tags.
- Backlinks.
- Internal Links.
- Note Templates.
- Search.
- Full-Text Search.
- Note History.
- Note Categories.
- Attachments.
- Evidence References.
- Link to Assets.
- Link to Findings.
- Link to Sessions.

Поддержать синтаксис ссылок:

    [[example.org]]
    [[192.168.1.10]]
    [[PostgreSQL]]
    [[3x-ui]]
    [[Finding-001]]

Поддержать Markdown Frontmatter.

Пример:

    ---
    title: PostgreSQL Audit
    type: database
    tags:
      - postgres
      - security
    target: 192.168.1.20
    ---

    # PostgreSQL Audit

    Обнаруженная конфигурация...

## 16.8. Automatic Note Visualization

PENTA должен автоматически превращать заметки в граф.

Например:

    Note: VPS Infrastructure
       |
       +---- [[3x-ui]]
       |
       +---- [[Xray]]
       |
       +---- [[Hysteria]]
       |
       +---- [[PostgreSQL]]
       |
       +---- [[Firewall]]

Поддержать:

- Автоматическое создание узлов из ссылок.
- Автоматическое построение обратных ссылок.
- Определение повторяющихся сущностей.
- Связь заметок с результатами аудита.
- Автоматические предложения связей.
- Ручное подтверждение неоднозначных связей.
- Фильтрацию по тегам.
- Отображение связанных заметок.
- Поиск потерянных и несвязанных заметок.

Не создавать автоматические утверждения о связях без достаточных оснований.

## 16.9. Graph Interaction

При клике на узел открывать боковую панель.

Например, пользователь нажимает на `3x-ui`.

Показывать:

    3X-UI

    Type: Proxy Management Panel
    Status: Detected
    Confidence: High

    Related:
    - Xray Core
    - PostgreSQL
    - HTTPS
    - VPN Nodes

    Evidence:
    - Detection Result
    - HTTP Metadata
    - Local Inventory

    Notes:
    - Panel Configuration
    - Security Review

    Findings:
    - Finding-004

    Actions:
    [Open Details]
    [Create Note]
    [View Evidence]
    [Show Neighbors]
    [Add Relationship]

## 16.10. Graph Views

Создать отдельные виды:

1. Infrastructure Graph.
2. Network Topology.
3. Attack Surface Graph.
4. Vulnerability Relationship Graph.
5. Proxy / VPN Graph.
6. Database Dependency Graph.
7. Knowledge Graph.
8. Evidence Graph.
9. Timeline Graph.
10. Project Graph.

Attack Surface Graph должен показывать зависимости и доступные точки входа для защитного анализа, а не генерировать инструкции эксплуатации.

## 16.11. Timeline Visualization

Отображать:

- Время обнаружения активов.
- Время появления сервисов.
- Время обнаружения проблем.
- Исправление проблем.
- Новые связи.
- Изменения инфраструктуры.
- Историю аудитов.

Поддержать сравнение графа до и после изменений.

## 16.12. Graph Export

Поддержать:

- JSON.
- GraphML.
- CSV.
- Mermaid.
- DOT.
- SVG.
- PNG.

Для заметок поддержать экспорт в обычный Markdown и совместимость с Obsidian Vault.

## 16.13. Local Dashboard Security

Обязательные требования:

- Bind to 127.0.0.1.
- No public exposure by default.
- Local session protection.
- CSRF Protection.
- Content Security Policy.
- Origin Validation.
- No External CDN.
- No External Telemetry.
- Secure File Access.
- Safe Markdown Rendering.
- No Arbitrary File Reads.
- No Arbitrary Command Execution.
- Explicit Confirmation for destructive local actions.

Dashboard должен работать офлайн после установки.

# 17. PLUGIN ARCHITECTURE

Создать внешнюю систему расширений.

Использовать отдельные процессы и JSON-RPC вместо нестабильного механизма Go plugins как единственного варианта.

Каждый плагин имеет manifest.yaml:

    id:
    name:
    version:
    description:
    author:
    supported_profiles:
    required_tools:
    permissions:
    input_schema:
    output_schema:

Поддержать:

- Plugin Registry.
- Compatibility Checks.
- Versioning.
- Integrity Checks.
- Permissions.
- Isolation.
- Timeouts.
- Logging.
- Enable / Disable.

# 18. DATABASE & SESSION MANAGEMENT

Использовать SQLite.

Таблицы:

- projects
- engagements
- scopes
- targets
- hosts
- services
- profiles
- modules
- scans
- tasks
- findings
- evidence
- tools
- tool_versions
- sessions
- reports
- audit_logs
- graph_nodes
- graph_edges
- notes
- note_links
- note_tags
- relationships
- graph_snapshots

Каждый аудит имеет уникальный ID.

Поддержать восстановление прерванных сессий.

Не хранить секреты в открытом виде.

# 19. FINDINGS ENGINE

Структура Finding:

- ID.
- Title.
- Description.
- Severity.
- CVSS.
- CWE.
- CVE.
- Affected Asset.
- Affected Service.
- Evidence.
- Source Tool.
- Confidence.
- Reproducibility.
- Impact.
- Remediation.
- References.
- First Seen.
- Last Seen.
- Status.

Severity:

- Critical.
- High.
- Medium.
- Low.
- Informational.

Поддержать:

- Deduplication.
- False Positive Detection.
- Finding Correlation.
- Confidence Scoring.
- CVE Matching.
- CWE Classification.
- Risk Prioritization.

Не придумывать CVE и CVSS.

# 20. EVIDENCE MANAGER

Сохранять:

- Raw Tool Output.
- JSON Output.
- HTTP Metadata.
- TLS Information.
- DNS Results.
- Network Inventory.
- Screenshots.
- PCAP / PCAPNG.
- Configuration Audit Results.
- Timestamps.
- Source Tool Version.

Редактировать секреты перед сохранением.

# 21. REPORT GENERATOR

Форматы:

- Markdown.
- HTML.
- JSON.
- SARIF.

Структура:

1. Executive Summary.
2. Audit Scope.
3. Methodology.
4. Infrastructure Overview.
5. Asset Inventory.
6. Network Findings.
7. Web Findings.
8. API Findings.
9. Proxy / VPN Findings.
10. Database Findings.
11. PostgreSQL Findings.
12. Identity Findings.
13. Configuration Findings.
14. Vulnerability Assessment.
15. Risk Classification.
16. Evidence.
17. Recommendations.
18. Remediation Roadmap.
19. Retest Results.
20. Tool Versions.
21. Appendix.

Отдельные отчёты:

- Technical Report.
- Executive Report.
- Developer Report.
- Infrastructure Report.
- PostgreSQL Report.
- API Security Report.
- Network Security Report.
- ProxyVPN Report.
- Enterprise Report.

# 22. DIFFERENTIAL SCANNING

Сравнивать предыдущие и новые аудиты.

Показывать:

- New Hosts.
- Removed Hosts.
- New Ports.
- Closed Ports.
- New Services.
- Removed Services.
- New Findings.
- Fixed Findings.
- Unchanged Findings.
- New Relationships.
- Removed Relationships.
- Infrastructure Changes.

Учитывать изменения Scope и настроек.

# 23. RESOURCE MANAGER

Контролировать:

- Free Disk Space.
- RAM.
- CPU.
- Concurrency.
- Network Rate.
- Log Size.
- Cache Size.
- Temporary Files.
- Installation Size.
- Database Size.

Поддержать Low Resource Mode для слабых компьютеров.

Не устанавливать тяжёлые зависимости без подтверждения.

# 24. LIVE DASHBOARD

В TUI показывать:

    PENTA LIVE AUDIT

    Target: example.org
    Profile: AUTO
    Preset: SAFE

    [==========------] 65%

    DNS                  DONE
    TLS                  DONE
    HTTP                 DONE
    PORTS                RUNNING
    SERVICES             WAITING
    VULNERABILITY        WAITING

    Findings:
    Critical: 0
    High:     1
    Medium:   2
    Low:      3
    Info:     5

    [L] Logs
    [D] Details
    [P] Pause
    [R] Resume
    [C] Cancel

Синхронизировать состояние TUI и Local Dashboard.

# 25. PROJECT DIRECTORY

Сохранить существующую структуру пользователя:

    pentest/
    ├── evidence/
    ├── network/
    ├── recon/
    ├── reports/
    ├── scope/
    ├── vulns/
    └── web/

Расширить:

    pentest/
    ├── evidence/
    ├── network/
    ├── recon/
    ├── reports/
    ├── scope/
    ├── vulns/
    ├── web/
    ├── database/
    ├── proxy/
    ├── vpn/
    ├── cloud/
    ├── identity/
    ├── wireless/
    ├── traffic/
    ├── notes/
    ├── graph/
    ├── logs/
    ├── sessions/
    ├── configs/
    └── profiles/

Не удалять существующие пользовательские данные.

Разделять исходный код PENTA и результаты конкретных аудитов.

# 26. SOURCE CODE ARCHITECTURE

    penta/
    ├── cmd/
    │   └── penta/
    │       └── main.go
    │
    ├── internal/
    │   ├── app/
    │   ├── cli/
    │   ├── tui/
    │   ├── dashboard/
    │   ├── wizard/
    │   ├── autodetect/
    │   ├── fingerprint/
    │   ├── profiles/
    │   ├── modules/
    │   ├── scanner/
    │   ├── scheduler/
    │   ├── scope/
    │   ├── tools/
    │   ├── installer/
    │   ├── proxyvpn/
    │   ├── database/
    │   ├── postgres/
    │   ├── graph/
    │   ├── notes/
    │   ├── findings/
    │   ├── evidence/
    │   ├── reporting/
    │   ├── resources/
    │   └── security/
    │
    ├── frontend/
    │   ├── src/
    │   ├── components/
    │   ├── graph/
    │   ├── dashboard/
    │   └── dist/
    │
    ├── profiles/
    │   ├── web/
    │   ├── network/
    │   ├── servers/
    │   ├── databases/
    │   ├── proxy/
    │   ├── vpn/
    │   ├── cloud/
    │   ├── identity/
    │   └── enterprise/
    │
    ├── modules/
    │   ├── dns/
    │   ├── network/
    │   ├── tls/
    │   ├── web/
    │   ├── api/
    │   ├── postgres/
    │   ├── proxy/
    │   ├── vpn/
    │   ├── linux/
    │   ├── windows/
    │   ├── cloud/
    │   └── enterprise/
    │
    ├── configs/
    ├── packaging/
    ├── docs/
    ├── tests/
    ├── examples/
    ├── scripts/
    ├── go.mod
    ├── Makefile
    ├── README.md
    └── LICENSE

# 27. CONFIGURATION

Глобальный файл:

    ~/.config/penta/config.yaml

Пример:

    general:
      language: ru
      color: true
      auto_detect: true

    scanner:
      concurrency: 3
      rate: 5
      timeout: 10s

    tools:
      auto_install: false
      managed_directory: ~/.local/share/penta/tools

    dashboard:
      enabled: true
      bind: 127.0.0.1
      port: auto

    graph:
      enabled: true
      autosave: true
      auto_relationships: true

    reports:
      default_format: markdown

    safety:
      require_scope: true
      require_confirmation: true
      allow_exploitation: false
      allow_dos: false
      allow_credential_attacks: false

# 28. INSTALLATION & DISTRIBUTION

Обеспечить:

- Один основной Go-бинарник.
- Arch PKGBUILD.
- Install Script.
- Проверку SHA256.
- Подписи.
- Dependency Checks.
- Tool Manager.
- Upgrade.
- Uninstall.
- Bash Completion.
- Zsh Completion.
- Fish Completion.

Команды:

    penta setup --preset core
    penta setup --preset full
    penta doctor

Установка должна быть максимально автоматизированной.

Не выполнять полное обновление Arch Linux автоматически.

Не использовать небезопасные источники и непроверенные бинарники.

# 29. SECURITY REQUIREMENTS

PENTA предназначен для авторизованного аудита.

Обязательные ограничения:

- Strict Scope Enforcement.
- No Stealth.
- No Automatic DoS.
- No Credential Brute Force.
- No Automatic Exploitation.
- No Unauthorized Access.
- No Configuration Modification.
- Rate Limiting.
- Resource Limits.
- Action Logging.
- Secret Redaction.
- Safe Process Execution.
- Command Injection Protection.
- Path Traversal Protection.
- Redirect Scope Validation.
- DNS Rebinding Protection.

Активные проверки требуют разрешения и соответствующего подтверждения.

Authenticated Audits должны использовать учётные записи с минимальными read-only правами.

# 30. TESTING

Обязательно:

- Unit Tests.
- Integration Tests.
- Scope Tests.
- Profile Detection Tests.
- Module Dependency Tests.
- Tool Manager Tests.
- Database Tests.
- Graph Tests.
- Notes Tests.
- Report Tests.
- CLI Tests.
- TUI Tests.
- Dashboard Tests.
- Security Tests.
- Fuzz Tests.

Сценарии:

1. HTTPS Landing.
2. REST API.
3. GraphQL API.
4. PostgreSQL.
5. Linux VPS.
6. Windows Server.
7. DNS Server.
8. Internal Network.
9. Active Directory.
10. Docker.
11. Kubernetes.
12. Multi-Tenant SaaS.
13. 3x-ui.
14. Marzban.
15. Remnawave.
16. Hiddify.
17. Xray.
18. Hysteria.
19. AmneziaWG.
20. WireGuard.
21. sing-box.

Использовать изолированные лабораторные среды и тестовые данные.

# 31. DOCUMENTATION

Создать документацию на русском языке:

- README.
- INSTALLATION.
- ARCHITECTURE.
- CLI REFERENCE.
- PROFILE REFERENCE.
- MODULE REFERENCE.
- TOOL MANAGER.
- AUTO-DETECT.
- SCOPE MANAGEMENT.
- DATABASE AUDIT.
- POSTGRESQL AUDIT.
- PROXYVPN AUDIT.
- 3X-UI AUDIT.
- XRAY AUDIT.
- HYSTERIA AUDIT.
- AMNEZIAWG AUDIT.
- NETWORK AUDIT.
- WEB AUDIT.
- API AUDIT.
- GRAPH VISUALIZATION.
- NOTES SYSTEM.
- DASHBOARD.
- REPORTING.
- TROUBLESHOOTING.
- SECURITY MODEL.
- CONTRIBUTING.

# 32. IMPLEMENTATION PHASES

Не реализовывать 200 профилей одновременно.

Создать расширяемую архитектуру и последовательно наполнять её рабочими модулями.

## PHASE 1 — GO CORE

- Cobra.
- Bubble Tea.
- Config.
- SQLite.
- Scope Engine.
- Profile Registry.
- Module Registry.
- Logging.
- Basic Report Generator.

## PHASE 2 — AUTO-DETECT

- Target Parser.
- DNS.
- TLS.
- HTTP.
- Fingerprinting.
- Confidence Scoring.
- Profile Recommendation.
- Questionnaire.

## PHASE 3 — TOOL MANAGER

- Tool Registry.
- Arch Support.
- Core Installation.
- Full Installation.
- Version Checks.
- Doctor.

## PHASE 4 — INITIAL PROFILES

- HTTPS Landing.
- Web Application.
- REST API.
- Linux VPS.
- DNS Server.
- PostgreSQL.
- Internal Network.
- VPN.
- Proxy Infrastructure.

## PHASE 5 — PROXYVPN INTELLIGENCE

- 3x-ui Detection.
- X-UI Detection.
- Marzban Detection.
- Remnawave Detection.
- Hiddify Detection.
- S-UI Detection.
- Xray Inventory.
- sing-box Inventory.
- Hysteria Inventory.
- AmneziaWG Inventory.
- WireGuard Inventory.
- ProxyVPN Security Reports.

## PHASE 6 — SCANNER ENGINE

- Nmap.
- DNS Tools.
- HTTP Tools.
- Nuclei.
- TLS Tools.
- PostgreSQL Audit.
- Linux Audit.
- Network Audit.

## PHASE 7 — KNOWLEDGE GRAPH

- Local Dashboard.
- Sigma.js.
- Graphology.
- Graph Database Model.
- Infrastructure Graph.
- Network Topology.
- Findings Graph.
- Notes System.
- Markdown Linking.
- Backlinks.
- Evidence Relationships.
- Timeline.
- Export.

## PHASE 8 — EXTENDED PROFILES

- Active Directory.
- Windows Server.
- MySQL.
- Redis.
- Cloud.
- Docker.
- Kubernetes.
- Wi-Fi.
- Enterprise.

## PHASE 9 — ADVANCED

- Plugin System.
- Differential Scanning.
- Advanced Reports.
- Evidence Manager.
- Live Dashboard.
- CI/CD.
- Advanced Graph Analytics.

# 33. ACCEPTANCE CRITERIA

Проект считается успешно реализованным, когда:

1. Собирается рабочий Go-бинарник.
2. CLI запускает интерактивный TUI.
3. AUTO-DETECT принимает домены, URL, IP и подсети.
4. Неизвестная инфраструктура не блокирует аудит.
5. Confidence подкрепляется доказательствами.
6. Работает ручной выбор профилей.
7. Работает комбинирование профилей.
8. Можно выбирать и исключать модули.
9. Работают CLI-флаги.
10. Scope Engine блокирует выход за разрешённую область.
11. Tool Manager устанавливает совместимые инструменты.
12. Установка не требует полного обновления Arch.
13. Отсутствие одного инструмента не ломает систему.
14. PostgreSQL имеет самостоятельный аудит.
15. Есть ProxyVPN Intelligence.
16. Есть обнаружение 3x-ui и аналогичных панелей.
17. Есть инвентаризация Xray, Hysteria и AmneziaWG.
18. Есть локальный Dashboard.
19. Есть интерактивная карта инфраструктуры.
20. Есть граф заметок.
21. Есть автоматические связи с доказательствами.
22. Есть сохранение сессий.
23. Есть продолжение прерванного аудита.
24. Есть сравнение аудитов.
25. Есть профессиональные отчёты.
26. Есть тесты и документация.

# 34. FINAL DEVELOPMENT INSTRUCTIONS

Перед началом:

1. Изучи существующий репозиторий.
2. Изучи текущую структуру файлов.
3. Не удаляй пользовательские данные.
4. Определи реализованные компоненты.
5. Определи недостающие компоненты.
6. Составь карту проекта.
7. Составь план реализации.
8. Начни разработку по фазам.

Не ограничивайся документацией и демонстрационными заглушками.

Нужен реальный работающий продукт.

Каждый реализованный модуль должен иметь:

- Рабочую реализацию.
- Обработку ошибок.
- Проверку входных данных.
- Тесты.
- Документацию.
- Структурированный результат.

Не заявлять, что функция работает, если она не реализована.

Не генерировать фиктивные результаты сканирования.

Не оставлять критические компоненты в виде TODO.

После каждой фазы:

- Собирать проект.
- Запускать тесты.
- Проверять CLI.
- Проверять TUI.
- Проверять Dashboard.
- Проверять безопасность.
- Обновлять документацию.

Начинать с рабочего CORE, AUTO-DETECT, SCOPE ENGINE и TOOL MANAGER.

Затем реализовать ProxyVPN Intelligence и PostgreSQL Audit.

После этого — Local Dashboard, Knowledge Graph и Notes System.

Остальные профили добавлять постепенно.

---

# FINAL PRODUCT VISION

PENTA — это единая платформа для автоматизированного аудита и изучения инфраструктуры.

Пользователь запускает:

    penta

Система определяет инфраструктуру, предлагает профиль, формирует план, проверяет инструменты, выполняет разрешённые проверки и сохраняет результаты.

Затем пользователь открывает:

    penta ui

И получает интерактивную локальную панель со всей инфраструктурой.

В ней можно увидеть:

- Какие серверы существуют.
- Какие домены им принадлежат.
- Какие сервисы запущены.
- Какие панели управления обнаружены.
- Какие VPN и Proxy-компоненты используются.
- Какие базы данных найдены.
- Какие зависимости существуют.
- Какие проблемы обнаружены.
- Какие доказательства подтверждают находки.
- Какие заметки относятся к конкретным объектам.
- Что изменилось с предыдущего аудита.

Можно кликать по объектам, создавать заметки, связывать сущности, открывать доказательства, изучать топологию и отслеживать историю изменений.

**ONE COMMAND. AUTO-DETECTION. SMART AUDIT. KNOWLEDGE GRAPH. PROFESSIONAL REPORT.**

PENTA должен стать не просто сканером, а полноценной локальной рабочей средой специалиста по информационной безопасности.