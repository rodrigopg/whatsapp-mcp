package main

import (
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// The panel is written in Portuguese and the Portuguese text is the key of its translations below.
// In the page templates a translatable text sits in [[...]] and is replaced before the template is
// parsed, so a translation may hold the same {{fields}} and <b> tags and is escaped like the
// original; in Go code it goes through tr. A new text needs an entry in panelStrings, and a new
// language a column there and a line in panelLanguages: TestPanelTranslationsComplete checks both.

const (
	langCookie  = "panel_lang"
	defaultLang = "pt" // no Accept-Language at all
)

var panelLanguages = []struct{ Code, Short, Name string }{
	{"pt", "PT", "Português"}, {"en", "EN", "English"}, {"ru", "RU", "Русский"},
}

var markedText = regexp.MustCompile(`\[\[(.+?)\]\]`)

// tr returns the Portuguese text in lang, or as it is when there is no translation.
func tr(lang, pt string) string {
	if s, ok := panelStrings[pt]; ok {
		switch lang {
		case "en":
			return s.en
		case "ru":
			return s.ru
		}
	}
	return pt
}

func localize(lang, html string) string {
	return markedText.ReplaceAllStringFunc(html, func(m string) string { return tr(lang, m[2:len(m)-2]) })
}

// panelTmpl holds one parsed set of pages per language.
var panelTmpl = parsePanel()

func parsePanel() map[string]*template.Template {
	out := make(map[string]*template.Template, len(panelLanguages))
	for _, l := range panelLanguages {
		t := template.Must(template.New("panel").Parse(localize(l.Code, panelHTML)))
		template.Must(t.New("tz.html").Parse(tzHTML))
		template.Must(t.New("settings").Parse(localize(l.Code, settingsHTML)))
		template.Must(t.New("insights").Parse(localize(l.Code, insightsHTML)))
		out[l.Code] = t
	}
	return out
}

func knownLang(code string) bool {
	for _, l := range panelLanguages {
		if l.Code == code {
			return true
		}
	}
	return false
}

// panelLang picks the page language: the one chosen in the panel, else the first one the browser
// asks for that the panel speaks, else English.
func panelLang(r *http.Request) string {
	if c, err := r.Cookie(langCookie); err == nil && knownLang(c.Value) {
		return c.Value
	}
	accept := r.Header.Get("Accept-Language")
	if accept == "" {
		return defaultLang
	}
	for _, item := range strings.Split(accept, ",") { // browsers list them in order of preference
		tag, _, _ := strings.Cut(item, ";")
		base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
		if knownLang(base) {
			return base
		}
	}
	return "en"
}

// switchLang handles ?lang=xx on a page: remember the choice and reload the page without it.
func switchLang(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	lang := q.Get("lang")
	if !knownLang(lang) {
		return false
	}
	// #nosec G124 -- a display preference, not a credential; Secure is set whenever the request came over HTTPS
	http.SetCookie(w, &http.Cookie{Name: langCookie, Value: lang, Path: "/status", MaxAge: 365 * 24 * 3600,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
	q.Del("lang")
	// #nosec G710 -- the path is one of the panel's own registered routes
	http.Redirect(w, r, (&url.URL{Path: r.URL.Path, RawQuery: q.Encode()}).String(), http.StatusSeeOther)
	return true
}

type langLink struct {
	Code, Short, Name, URL string
	Current                bool
}

// pageLang is embedded in every page view: the language and time zone of this browser.
type pageLang struct {
	Lang  string
	Zone  string
	loc   *time.Location
	Langs []langLink
}

// newPageLang builds the switcher of the page at path, keeping its other query parameters.
func newPageLang(r *http.Request, path string) pageLang {
	v := pageLang{Lang: panelLang(r), loc: panelZone(r)}
	v.Zone = zoneLabel(time.Now().In(v.loc))
	q := r.URL.Query()
	q.Del("m") // a one-time message
	for _, l := range panelLanguages {
		q.Set("lang", l.Code)
		v.Langs = append(v.Langs, langLink{Code: l.Code, Short: l.Short, Name: l.Name, URL: path + "?" + q.Encode(), Current: l.Code == v.Lang})
	}
	return v
}

type translation struct{ en, ru string }

var panelStrings = map[string]translation{
	// every page
	"pt-BR":                        {"en", "ru"},
	"Seu WhatsApp":                 {"Your WhatsApp", "Ваш WhatsApp"},
	"Idioma do painel":             {"Panel language", "Язык панели"},
	"Páginas":                      {"Pages", "Страницы"},
	"Início":                       {"Home", "Главная"},
	"Insights":                     {"Insights", "Статистика"},
	"Configurações":                {"Settings", "Настройки"},
	"Horários em {{.Zone}}":        {"Times in {{.Zone}}", "Часовой пояс: {{.Zone}}"},
	"Sair do painel":               {"Sign out", "Выйти из панели"},
	"Chave do painel":              {"Panel key", "Ключ панели"},
	"Entrar":                       {"Sign in", "Войти"},
	"Insights · Seu WhatsApp":      {"Insights · Your WhatsApp", "Статистика · Ваш WhatsApp"},
	"Configurações · Seu WhatsApp": {"Settings · Your WhatsApp", "Настройки · Ваш WhatsApp"},
	"Esta bridge não tem chave configurada, então o painel só abre no próprio computador, pelo endereço localhost.": {
		"This bridge has no key set, so the panel only opens on the same computer, at the localhost address.",
		"У этого моста не задан ключ, поэтому панель открывается только на этом же компьютере, по адресу localhost."},

	// connection state
	"Conectado":  {"Connected", "Подключено"},
	"Tudo certo": {"All good", "Всё в порядке"},
	"Seu WhatsApp está ligado e guardando mensagens.": {"Your WhatsApp is connected and saving messages.", "WhatsApp подключён, сообщения сохраняются."},
	"Atenção": {"Attention", "Внимание"},
	"Conectado, mas nenhuma mensagem nova há {{.StallHours}} h": {"Connected, but no new messages for {{.StallHours}} h", "Подключено, но новых сообщений нет уже {{.StallHours}} ч"},
	"Pode ser normal se ninguém te escreveu. Se você sabe que chegou mensagem, reconecte.": {
		"This can be normal if nobody wrote to you. If you know a message arrived, reconnect.",
		"Так бывает, если вам никто не писал. Если вы знаете, что сообщения приходили, переподключитесь."},
	"Quase lá":                          {"Almost there", "Почти готово"},
	"Conectado! Baixando seu histórico": {"Connected! Downloading your history", "Подключено! Загружается история"},
	"Pode levar alguns minutos. {{.Messages}} mensagens guardadas até agora.": {
		"This can take a few minutes. Messages saved so far: {{.Messages}}.", "Это может занять несколько минут. Сохранено сообщений: {{.Messages}}."},
	"Aguardando":           {"Waiting", "Ожидание"},
	"Conecte seu WhatsApp": {"Connect your WhatsApp", "Подключите WhatsApp"},
	"No computador, escaneie o código QR com o celular. Se esta página está aberta no próprio celular, conecte pelo número.": {
		"On a computer, scan the QR code with your phone. If this page is open on the phone itself, connect with your phone number.",
		"На компьютере отсканируйте QR-код телефоном. Если страница открыта на самом телефоне, подключитесь по номеру."},
	"Desconectado": {"Disconnected", "Отключено"},
	"O WhatsApp desligou este aparelho em {{.LoggedOut}}": {"WhatsApp unlinked this device on {{.LoggedOut}}", "WhatsApp отвязал это устройство {{.LoggedOut}}"},
	"Acontece quando você remove o aparelho no celular ou fica muito tempo sem abrir o WhatsApp. Conecte de novo para voltar.": {
		"This happens when you remove the device on your phone or do not open WhatsApp for a long time. Connect again to resume.",
		"Так бывает, если удалить устройство в телефоне или долго не открывать WhatsApp. Подключите его заново."},
	"Pausado": {"Paused", "Пауза"},
	"O WhatsApp pausou este aparelho por segurança": {"WhatsApp paused this device for security", "WhatsApp приостановил это устройство в целях безопасности"},
	"Insistir pode piorar. A bridge tenta sozinha em {{.HoldMinutes}} min. Suas mensagens antigas continuam disponíveis.": {
		"Trying again now can make it worse. The bridge retries by itself in {{.HoldMinutes}} min. Your older messages stay available.",
		"Повторные попытки могут навредить. Мост попробует сам через {{.HoldMinutes}} мин. Старые сообщения по-прежнему доступны."},
	"Parado": {"Stopped", "Остановлено"},
	"O WhatsApp recusou esta versão da bridge": {"WhatsApp refused this version of the bridge", "WhatsApp не принимает эту версию моста"},
	"É preciso atualizar a bridge. Suas mensagens antigas continuam disponíveis.": {
		"The bridge needs an update. Your older messages stay available.", "Мост нужно обновить. Старые сообщения по-прежнему доступны."},
	"Sem conexão":                                  {"Offline", "Нет связи"},
	"Sem conexão com o WhatsApp":                   {"No connection to WhatsApp", "Нет связи с WhatsApp"},
	"A bridge está tentando de novo sozinha.":      {"The bridge is retrying by itself.", "Мост сам пытается подключиться снова."},
	"O código QR venceu":                           {"The QR code expired", "Срок действия QR-кода истёк"},
	"Peça um novo quando for conectar.":            {"Ask for a new one when you are ready to connect.", "Запросите новый, когда будете готовы подключиться."},
	"Preparando o código QR":                       {"Preparing the QR code", "QR-код готовится"},
	"Esta página se atualiza sozinha.":             {"This page refreshes by itself.", "Страница обновляется сама."},
	"Esta página se atualiza sozinha a cada 10 s.": {"This page refreshes by itself every 10 s.", "Страница обновляется сама каждые 10 с."},

	// pairing
	"Código QR para conectar o WhatsApp":                             {"QR code to connect WhatsApp", "QR-код для подключения WhatsApp"},
	"No celular, abra o WhatsApp":                                    {"Open WhatsApp on your phone", "Откройте WhatsApp на телефоне"},
	"Toque em <b>Aparelhos conectados</b>":                           {"Tap <b>Linked devices</b>", "Нажмите <b>Связанные устройства</b>"},
	"Toque em <b>Conectar um aparelho</b> e aponte para o código":    {"Tap <b>Link a device</b> and point the camera at the code", "Нажмите <b>Привязка устройства</b> и наведите камеру на код"},
	"Mostrar novo código QR":                                         {"Show a new QR code", "Показать новый QR-код"},
	"Conectar pelo número":                                           {"Connect with your phone number", "Подключить по номеру"},
	"Código para o número terminado em {{.Last4}}:":                  {"Code for the number ending in {{.Last4}}:", "Код для номера, который заканчивается на {{.Last4}}:"},
	"Copiar código":                                                  {"Copy code", "Скопировать код"},
	"No WhatsApp, toque em <b>Aparelhos conectados</b>":              {"In WhatsApp, tap <b>Linked devices</b>", "В WhatsApp нажмите <b>Связанные устройства</b>"},
	"Toque em <b>Conectar um aparelho</b>":                           {"Tap <b>Link a device</b>", "Нажмите <b>Привязка устройства</b>"},
	"Embaixo, toque em <b>Conectar com número de telefone</b>":       {"At the bottom, tap <b>Link with phone number instead</b>", "Внизу нажмите <b>Связать по номеру телефона</b>"},
	"Digite o código":                                                {"Enter the code", "Введите код"},
	"Vale por mais":                                                  {"Valid for another", "Действует ещё"},
	"Gerar outro código":                                             {"Get another code", "Получить другой код"},
	"Não aceitou? Tentar {{.Alt}}":                                   {"Not accepted? Try {{.Alt}}", "Не подошёл? Попробовать {{.Alt}}"},
	"Tentar o mesmo número {{.Alt}}":                                 {"Try the same number {{.Alt}}", "Попробовать тот же номер {{.Alt}}"},
	"com o 9":                                                        {"with the 9", "с цифрой 9"},
	"sem o 9":                                                        {"without the 9", "без цифры 9"},
	"Usar outro número":                                              {"Use another number", "Другой номер"},
	"O código que você pediu não vale mais. Gere outro.":             {"The code you asked for no longer works. Get another one.", "Запрошенный код больше не действует. Получите новый."},
	"Gerar outro código para o número terminado em {{.Last4}}":       {"Get another code for the number ending in {{.Last4}}", "Получить новый код для номера, который заканчивается на {{.Last4}}"},
	"Use se esta página está aberta no próprio celular do WhatsApp.": {"Use this if the page is open on the phone that has WhatsApp.", "Подходит, если страница открыта на том же телефоне, где стоит WhatsApp."},
	"62 99999-9999":                                                  {"+1 555 123 4567", "+7 900 000-00-00"},
	"Seu número de WhatsApp com DDD":                                 {"Your WhatsApp number with + and the country code", "Ваш номер WhatsApp с + и кодом страны"},
	"Gerar código":                                                   {"Get code", "Получить код"},
	"Copiar":                                                         {"Copy", "Скопировать"},
	"Copiado":                                                        {"Copied", "Скопировано"},
	"Este código venceu. Gere outro.":                                {"This code expired. Get another one.", "Срок действия кода истёк. Получите новый."},

	// home
	"Reconectar": {"Reconnect", "Переподключить"},
	"Não apaga nada e não pede QR de novo.":            {"Deletes nothing and does not ask for the QR again.", "Ничего не удаляет и не просит QR-код заново."},
	"Precisa reconectar? Entre com a chave do painel.": {"Need to reconnect? Sign in with the panel key.", "Нужно переподключить? Войдите с ключом панели."},
	"Resumo":                     {"Summary", "Сводка"},
	"Conta":                      {"Account", "Аккаунт"},
	"não conectada":              {"not connected", "не подключён"},
	"Ligada há":                  {"Running for", "Работает"},
	"Mensagens guardadas":        {"Messages saved", "Сохранено сообщений"},
	"Última mensagem":            {"Last message", "Последнее сообщение"},
	"nenhuma":                    {"none", "нет"},
	"Ligar ao Claude ou ChatGPT": {"Connect to Claude or ChatGPT", "Подключить к Claude или ChatGPT"},
	"Primeiro conecte o WhatsApp. Depois aparece aqui o link para colar no Claude ou no ChatGPT.": {
		"Connect WhatsApp first. Then the link to paste into Claude or ChatGPT appears here.",
		"Сначала подключите WhatsApp. Потом здесь появится ссылка, которую нужно вставить в Claude или ChatGPT."},
	"Para ver o link do conector, reconectar e testar, entre com a chave do painel. Ela aparece no fim da instalação.": {
		"To see the connector link, reconnect and run the test, sign in with the panel key. It is shown at the end of the installation.",
		"Чтобы увидеть ссылку коннектора, переподключить или проверить связь, войдите с ключом панели. Его показывают в конце установки."},
	"O mesmo link serve para os dois.":                       {"The same link works for both.", "Ссылка одна для обоих."},
	"Link do conector":                                       {"Connector link", "Ссылка коннектора"},
	"Onde colar no Claude":                                   {"Where to paste it in Claude", "Куда вставить в Claude"},
	"Abra <b>Personalizar → Conectores</b>":                  {"Open <b>Customize → Connectors</b>", "Откройте <b>Customize → Connectors</b>"},
	"Toque em <b>Adicionar conector personalizado</b>":       {"Choose <b>Add custom connector</b>", "Нажмите <b>Add custom connector</b>"},
	"Cole o link e confirme":                                 {"Paste the link and confirm", "Вставьте ссылку и подтвердите"},
	"Na janela que abrir, digite a <b>senha do conector</b>": {"In the window that opens, enter the <b>connector passphrase</b>", "В открывшемся окне введите <b>пароль коннектора</b>"},
	"Onde colar no ChatGPT":                                  {"Where to paste it in ChatGPT", "Куда вставить в ChatGPT"},
	"Abra <b>Configurações → Apps e conectores → Configurações avançadas</b> e ligue o <b>modo desenvolvedor</b> (depende do seu plano)": {
		"Open <b>Settings → Apps &amp; Connectors → Advanced settings</b> and turn on <b>Developer mode</b> (depends on your plan)",
		"Откройте <b>Настройки → Приложения и коннекторы → Расширенные настройки</b> и включите <b>режим разработчика</b> (зависит от тарифа)"},
	"Toque em <b>Criar</b>":              {"Choose <b>Create</b>", "Нажмите <b>Создать</b>"},
	"Cole o link e escolha <b>OAuth</b>": {"Paste the link and choose <b>OAuth</b>", "Вставьте ссылку и выберите <b>OAuth</b>"},
	"Os nomes dos menus podem mudar. A senha do conector é a que você escolheu na instalação; este painel não mostra nem guarda essa senha.": {
		"Menu names may change. The connector passphrase is the one you chose during installation; this panel neither shows nor stores it.",
		"Названия пунктов меню могут меняться. Пароль коннектора вы задали при установке; панель его не показывает и не хранит."},
	"O conector remoto não está configurado nesta instalação. Veja no README como ligar o acesso pelo Claude e ChatGPT na web (MCP_PUBLIC_URL).": {
		"The remote connector is not set up on this installation. The README explains how to turn on access from Claude and ChatGPT on the web (MCP_PUBLIC_URL).",
		"Удалённый коннектор в этой установке не настроен. Как включить доступ из веб-версий Claude и ChatGPT, описано в README (MCP_PUBLIC_URL)."},
	"O Claude me alcança?": {"Can Claude reach me?", "Доступен ли я для Claude?"},
	"Confere se o endereço do conector responde pelo caminho público, o mesmo que o Claude e o ChatGPT usam.": {
		"Checks that the connector address answers on the public path, the same one Claude and ChatGPT use.",
		"Проверяет, отвечает ли коннектор по публичному адресу, которым пользуются Claude и ChatGPT."},
	"Testar de novo":                      {"Test again", "Проверить ещё раз"},
	"Testar agora":                        {"Test now", "Проверить"},
	"Sim, o caminho até você está aberto": {"Yes, the path to you is open", "Да, путь к вам открыт"},
	"Endereço público respondeu em {{.Took}}: DNS, certificado, túnel e conector no ar.": {
		"The public address answered in {{.Took}}: DNS, certificate, tunnel and connector are up.",
		"Публичный адрес ответил за {{.Took}}: DNS, сертификат, туннель и коннектор работают."},
	"Não, o Claude não consegue chegar até você":                                 {"No, Claude cannot reach you", "Нет, Claude не может до вас достучаться"},
	"O WhatsApp continua guardando suas mensagens; nada se perde enquanto isso.": {"Your messages are still being saved; nothing is lost in the meantime.", "Сообщения продолжают сохраняться, ничего не теряется."},
	"Testado a partir deste servidor às {{$.DiagAt}}. Não confere a senha do conector.": {
		"Tested from this server at {{$.DiagAt}}. The connector passphrase is not checked.", "Проверено с этого сервера в {{$.DiagAt}}. Пароль коннектора не проверяется."},
	"Último acesso à API":                                    {"Last API access", "Последнее обращение к API"},
	"nenhum desde que a bridge ligou":                        {"none since the bridge started", "не было с запуска моста"},
	"Inclui a transcrição de áudios, que usa a mesma chave.": {"Includes audio transcription, which uses the same key.", "Включая расшифровку аудио: она использует тот же ключ."},
	"02/01":          {"Jan 2", "02.01"},
	"02/01 15:04":    {"Jan 2, 15:04", "02.01 15:04"},
	"02/01 15:04:05": {"Jan 2, 15:04:05", "02.01 15:04:05"},
	"02/01 às 15:04": {"Jan 2 at 15:04", "02.01 в 15:04"},

	// connector test
	"O endereço público do conector não está configurado (MCP_PUBLIC_URL).": {"The connector's public address is not set (MCP_PUBLIC_URL).", "Публичный адрес коннектора не задан (MCP_PUBLIC_URL)."},
	"O endereço público do conector é inválido.":                            {"The connector's public address is invalid.", "Публичный адрес коннектора указан неверно."},
	"O endereço não existe na internet (DNS). Confira o domínio.":           {"The address does not exist on the internet (DNS). Check the domain.", "Такого адреса нет в интернете (DNS). Проверьте домен."},
	"O certificado de segurança (HTTPS) do endereço é inválido ou venceu.":  {"The address has an invalid or expired security certificate (HTTPS).", "Сертификат безопасности (HTTPS) недействителен или просрочен."},
	"O endereço público não respondeu. Causa provável: o túnel HTTPS ou o servidor do conector está parado.": {
		"The public address did not answer. Likely cause: the HTTPS tunnel or the connector server is down.",
		"Публичный адрес не ответил. Вероятно, остановлен HTTPS-туннель или сервер коннектора."},
	"O endereço responde, mas o conector não está com o login (OAuth) ligado.": {"The address answers, but the connector does not have sign-in (OAuth) turned on.", "Адрес отвечает, но у коннектора не включён вход (OAuth)."},
	"O endereço respondeu com erro %d. O servidor do conector pode estar parado atrás do túnel.": {
		"The address answered with error %d. The connector server may be down behind the tunnel.",
		"Адрес ответил ошибкой %d. Возможно, сервер коннектора за туннелем остановлен."},
	"Quem respondeu nesse endereço não é o conector deste WhatsApp.": {"What answered at this address is not this WhatsApp's connector.", "По этому адресу ответил не коннектор этого WhatsApp."},

	// one-time messages
	"Muitas tentativas erradas. Tente de novo em 15 minutos.": {"Too many wrong attempts. Try again in 15 minutes.", "Слишком много неверных попыток. Попробуйте через 15 минут."},
	"Reconectado.": {"Reconnected.", "Переподключено."},
	"Salvo.":       {"Saved.", "Сохранено."},
	"App desligado. Para voltar, ele vai pedir a senha do conector.": {"App disconnected. To come back, it will ask for the connector passphrase.", "Приложение отключено. Чтобы вернуться, оно запросит пароль коннектора."},
	"Não deu para salvar agora. Nada mudou.":                         {"Could not save right now. Nothing changed.", "Не удалось сохранить. Ничего не изменилось."},
	"Valor inválido. Nada mudou.":                                    {"Invalid value. Nothing changed.", "Недопустимое значение. Ничего не изменилось."},
	"Digite a palavra exatamente para confirmar.":                    {"Type the word exactly to confirm.", "Для подтверждения введите слово в точности."},
	"Não deu para desconectar: a bridge precisa estar conectada ao WhatsApp. Reconecte e tente de novo.": {
		"Could not disconnect: the bridge has to be connected to WhatsApp. Reconnect and try again.",
		"Не удалось отключить: мост должен быть подключён к WhatsApp. Переподключите его и попробуйте снова."},
	"Chave errada. Confira e tente de novo.":                             {"Wrong key. Check it and try again.", "Неверный ключ. Проверьте и попробуйте снова."},
	"O WhatsApp pediu para esperar; reconectar agora não é possível.":    {"WhatsApp asked to wait; reconnecting is not possible now.", "WhatsApp просит подождать, сейчас переподключиться нельзя."},
	"Não deu para reconectar agora. A bridge continua tentando sozinha.": {"Could not reconnect right now. The bridge keeps trying by itself.", "Сейчас переподключиться не удалось. Мост продолжит попытки сам."},
	"Confira o número: DDD e telefone, por exemplo 62 99999-9999.": {
		"Check the number: + and the country code first, for example +1 555 123 4567.", "Проверьте номер: он начинается с + и кода страны, например +7 900 000-00-00."},
	"O WhatsApp não gerou o código para esse número. Confira o número e tente de novo.": {"WhatsApp did not issue a code for this number. Check the number and try again.", "WhatsApp не выдал код для этого номера. Проверьте номер и попробуйте снова."},
	"Muitos códigos pedidos em pouco tempo. Espere alguns minutos ou use o código QR.":  {"Too many codes in a short time. Wait a few minutes or use the QR code.", "Слишком много запросов кода подряд. Подождите несколько минут или используйте QR-код."},
	"Já estou gerando um código. Espere alguns segundos.":                               {"A code is already on its way. Wait a few seconds.", "Код уже запрашивается. Подождите несколько секунд."},
	"A conexão com o WhatsApp ainda está começando. Tente de novo em alguns segundos.":  {"The connection to WhatsApp is still starting. Try again in a few seconds.", "Подключение к WhatsApp ещё устанавливается. Попробуйте через несколько секунд."},
	"Este WhatsApp já está conectado.":                                                  {"This WhatsApp is already connected.", "Этот WhatsApp уже подключён."},
	"Reconectou há pouco. Tente de novo em %d s.":                                       {"It reconnected a moment ago. Try again in %d s.", "Переподключение было только что. Попробуйте через %d с."},

	// settings
	"Para mudar as configurações, entre com a chave do painel.": {"To change the settings, sign in with the panel key.", "Чтобы менять настройки, войдите с ключом панели."},
	"Nova chave do painel": {"New panel key", "Новый ключ панели"},
	"Guarde agora: ela não aparece de novo. Os outros navegadores já saíram; este continua dentro.": {
		"Save it now: it is not shown again. The other browsers are signed out; this one stays in.",
		"Сохраните его сейчас: больше он не появится. Остальные браузеры уже вышли, этот остаётся в панели."},
	"Avisos":                                {"Alerts", "Предупреждения"},
	"vale na hora":                          {"takes effect at once", "действует сразу"},
	"Avisar quando ficar sem mensagem nova": {"Warn when there are no new messages for", "Предупреждать, если нет новых сообщений"},
	"É o aviso amarelo da página inicial.":  {"This is the yellow notice on the home page.", "Это жёлтое предупреждение на главной странице."},
	"3 horas":                               {"3 hours", "3 часа"},
	"6 horas":                               {"6 hours", "6 часов"},
	"12 horas":                              {"12 hours", "12 часов"},
	"Nunca":                                 {"Never", "Никогда"},
	"Salvar":                                {"Save", "Сохранить"},
	"O que a IA pode fazer":                 {"What the AI can do", "Что разрешено ИИ"},
	"Somente leitura":                       {"Read-only", "Только чтение"},
	"A IA lê e resume, mas não envia mensagem, não arquiva e não reage.": {"The AI reads and summarizes, but does not send messages, archive or react.", "ИИ читает и пересказывает, но не отправляет сообщения, не архивирует и не ставит реакции."},
	"Apps conectados": {"Connected apps", "Подключённые приложения"},
	"App sem nome":    {"Unnamed app", "Приложение без названия"},
	"Para listar e desligar o Claude e o ChatGPT por aqui, a instalação precisa informar onde o conector guarda os acessos (MCP_OAUTH_DB).": {
		"To list and disconnect Claude and ChatGPT here, the installation has to say where the connector keeps its logins (MCP_OAUTH_DB).",
		"Чтобы видеть и отключать здесь Claude и ChatGPT, в установке нужно указать, где коннектор хранит доступы (MCP_OAUTH_DB)."},
	"Não consegui ler os acessos do conector agora.": {"Could not read the connector's logins right now.", "Сейчас не удалось прочитать доступы коннектора."},
	"Nenhum app conectado pela internet agora.":      {"No app is connected over the internet right now.", "Сейчас нет приложений, подключённых через интернет."},
	"acesso válido até {{.Until}}":                   {"access valid until {{.Until}}", "доступ действует до {{.Until}}"},
	"Desligar":                                       {"Disconnect", "Отключить"},
	"Desligar tira o acesso na hora; para voltar, o app pede a senha do conector de novo. Apps ligados direto neste computador não aparecem aqui.": {
		"Disconnecting removes access at once; to come back, the app asks for the connector passphrase again. Apps connected directly on this computer are not listed here.",
		"Доступ пропадает сразу; чтобы вернуться, приложение снова запросит пароль коннектора. Приложения, подключённые прямо на этом компьютере, здесь не показаны."},
	"Áudios em texto":                    {"Audio to text", "Аудио в текст"},
	"vale no próximo áudio":              {"applies to the next audio", "со следующего аудио"},
	"Transcrever áudios recebidos":       {"Transcribe received audio", "Расшифровывать входящие аудио"},
	"Transcrever também os que eu envio": {"Also transcribe the ones I send", "Расшифровывать и мои исходящие"},
	"Idioma":                             {"Language", "Язык"},
	"Português":                          {"Portuguese", "Португальский"},
	"Detectar sozinho":                   {"Detect automatically", "Определять автоматически"},
	"Inglês":                             {"English", "Английский"},
	"Espanhol":                           {"Spanish", "Испанский"},
	"Chave do serviço de transcrição":    {"Transcription service key", "Ключ сервиса расшифровки"},
	"Configurada. Digite só para trocar": {"Set. Type only to replace it", "Задан. Введите, только чтобы заменить"},
	"Cole a chave aqui":                  {"Paste the key here", "Вставьте ключ"},
	"A chave nunca é mostrada.":          {"The key is never shown.", "Ключ никогда не показывается."},
	"Só tem efeito se a transcrição foi ligada na instalação.":                          {"Only works if transcription was turned on during installation.", "Работает, только если расшифровку включили при установке."},
	"Trocar a chave tira o acesso de todos os navegadores que já entraram, menos este.": {"Changing the key signs out every browser except this one.", "После смены ключа выйдут все браузеры, кроме этого."},
	"Gerar nova chave":             {"Generate a new key", "Создать новый ключ"},
	"Sair de todos os navegadores": {"Sign out of all browsers", "Выйти во всех браузерах"},
	"Só pela instalação":           {"Only in the installation", "Только при установке"},
	"Estas ficam fora da web de propósito: quem roubasse a chave do painel poderia desviar suas mensagens.": {
		"These are kept off the web on purpose: whoever stole the panel key could redirect your messages.",
		"Этого намеренно нет в панели: укравший её ключ мог бы перенаправить ваши сообщения."},
	"Para onde a bridge avisa mensagens novas (webhook)": {"Where the bridge reports new messages (webhook)", "Куда мост сообщает о новых сообщениях (webhook)"},
	"Endereço e porta em que a bridge atende":            {"Address and port the bridge listens on", "Адрес и порт моста"},
	"Endereço público do conector":                       {"Public address of the connector", "Публичный адрес коннектора"},
	"Desconectar este WhatsApp":                          {"Disconnect this WhatsApp", "Отключить этот WhatsApp"},
	"Desliga a bridge do seu número. As mensagens já guardadas ficam; para voltar, escaneie o QR de novo.": {
		"Unlinks the bridge from your number. Messages already saved stay; to come back, scan the QR again.",
		"Отвязывает мост от вашего номера. Сохранённые сообщения остаются; чтобы вернуться, отсканируйте QR-код заново."},
	"Desconectar…":                    {"Disconnect…", "Отключить…"},
	"Digite {{.Word}} para confirmar": {"Type {{.Word}} to confirm", "Введите {{.Word}} для подтверждения"},
	unpairWord:                        {"DISCONNECT", "ОТКЛЮЧИТЬ"},
	"Desconectar agora":               {"Disconnect now", "Отключить сейчас"},
	"WhatsApp desconectado":           {"WhatsApp disconnected", "WhatsApp отключён"},
	"A bridge está reiniciando. Esta página volta sozinha para o painel em 10 s, onde aparece o novo código QR.": {
		"The bridge is restarting. This page returns to the panel by itself in 10 s, where the new QR code appears.",
		"Мост перезапускается. Через 10 с страница сама вернётся в панель, где появится новый QR-код."},

	// insights
	"Os números das suas conversas só aparecem para quem entrou com a chave do painel.": {"The numbers about your chats are shown only after signing in with the panel key.", "Статистика чатов видна только после входа с ключом панели."},
	"Período":        {"Period", "Период"},
	"{{.}} dias":     {"{{.}} days", "{{.}} дн."},
	"Mostrar nomes":  {"Show names", "Показать имена"},
	"Ocultar nomes":  {"Hide names", "Скрыть имена"},
	"Conversa %d":    {"Chat %d", "Чат %d"},
	"(texto oculto)": {"(text hidden)", "(текст скрыт)"},
	"Não deu para calcular todos os números agora. Tente de novo em instantes.": {"Could not work out all the numbers right now. Try again in a moment.", "Не удалось посчитать все показатели. Попробуйте чуть позже."},
	"Mensagens": {"Messages", "Сообщения"},
	"{{.Rec}} recebidas · {{.Sent}} enviadas":         {"{{.Rec}} received · {{.Sent}} sent", "получено {{.Rec}} · отправлено {{.Sent}}"},
	"Conversas ativas":                                {"Active chats", "Активные чаты"},
	"{{.Groups}} grupos":                              {"groups: {{.Groups}}", "групп: {{.Groups}}"},
	"Você responde em":                                {"You reply in", "Вы отвечаете за"},
	"mediana, conversas diretas":                      {"median, direct chats", "медиана, личные чаты"},
	"Esperando você":                                  {"Waiting for you", "Ждут вас"},
	"{{.WaitingOld}} há mais de um dia":               {"{{.WaitingOld}} for more than a day", "больше суток: {{.WaitingOld}}"},
	"Ainda não há mensagens guardadas neste período.": {"No messages saved in this period yet.", "За этот период сохранённых сообщений пока нет."},
	"Mensagens por dia":                               {"Messages per day", "Сообщения по дням"},
	"Recebidas":                                       {"Received", "Получено"},
	"Enviadas":                                        {"Sent", "Отправлено"},
	"Mensagens recebidas e enviadas por dia":          {"Messages received and sent per day", "Полученные и отправленные сообщения по дням"},
	"%s: %d recebidas, %d enviadas":                   {"%s: %d received, %d sent", "%s: получено %d, отправлено %d"},
	"Ver como tabela (últimos 7 dias)":                {"View as a table (last 7 days)", "Показать таблицей (последние 7 дней)"},
	"Quando você mais conversa":                       {"When you chat the most", "Когда вы чаще переписываетесь"},
	"%s %02dh: %d mensagens":                          {"%s %02d:00: %d messages", "%s %02d:00, сообщений: %d"},
	"Seg":                                             {"Mon", "Пн"}, "Ter": {"Tue", "Вт"}, "Qua": {"Wed", "Ср"}, "Qui": {"Thu", "Чт"},
	"Sex": {"Fri", "Пт"}, "Sáb": {"Sat", "Сб"}, "Dom": {"Sun", "Вс"},
	"menos":                           {"less", "меньше"},
	"mais":                            {"more", "больше"},
	"Conversas mais movimentadas":     {"Busiest chats", "Самые активные чаты"},
	"{{.Name}}: {{.Count}} mensagens": {"{{.Name}}: {{.Count}} messages", "{{.Name}}, сообщений: {{.Count}}"},
	"Esperando sua resposta":          {"Waiting for your reply", "Ждут вашего ответа"},
	"há %s":                           {"for %s", "уже %s"},
	"%d s":                            {"%d s", "%d с"},
	"%d min":                          {"%d min", "%d мин"},
	"%d h":                            {"%d h", "%d ч"},
	"%d dias":                         {"%d days", "%d дн."},
	"Nada pendente com você.":         {"Nothing is waiting for you.", "От вас ничего не ждут."},
	"Vem das pendências que a IA registra para o resumo da manhã.": {"Comes from the open items the AI records for the morning summary.", "Берётся из незакрытых дел, которые ИИ отмечает для утренней сводки."},
	"Áudios recebidos": {"Audio received", "Входящие аудио"},
	"Recebidos":        {"Received", "Получено"},
	"Transcritos":      {"Transcribed", "Расшифровано"},
	"Tudo é calculado neste servidor a partir das mensagens guardadas. Nenhum número sai daqui.": {"Everything is computed on this server from the saved messages. No number leaves it.", "Всё считается на этом сервере по сохранённым сообщениям. Наружу ничего не уходит."},
}
