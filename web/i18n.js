'use strict';
// UI strings. Language: ?lang=, then `lang` in the config, then English.
// To add a language, copy the `en` block; a missing key falls back to English.
const I18N = {
  en: {
    callmap: 'call map', chart: 'chart', window: 'window', until: 'until',
    live: 'live', m15: '15 min', h1: '1 h', h6: '6 h', h24: '24 h', d7: '7 days',
    graphAria: 'Graph of services and stores', frameAria: 'Frame', speedAria: 'Speed',
    lgOk: 'service call', lgStore: 'store access', lgFail: 'failure (stays until a successful call)',
    lgCut: 'the called node is down', cutNote: '{0} is down: calls are not measured',
    lgSlow: 'slower than the threshold', lgIdle: 'not called for a while', lgDeclared: 'declared, not seen yet',
    lgThick: 'thickness and number = calls per frame',
    frameBack: '◀ frame', frameFwd: 'frame ▶', pause: 'Pause', play: 'Play', zoom: 'Detail ±5 min', goLive: 'Live',
    node: 'Node', unselect: 'clear selection', nodes: 'Nodes', events: 'Events',
    uS: ' s', uMin: ' min', uH: ' h', uD: ' d',
    external: 'external', offline: 'offline', online: 'online', partial: 'partial', noData: 'no data',
    failures: 'failures {0}', failuresOf: 'failures {0} of {1}', firstCall: 'first call',
    noEvents: 'No failures or state changes yet.', gap: 'no frames for {0} before this one',
    stExt: 'external, not probed', stUnknown: 'no data', stDown: 'offline', stDegraded: 'partially up', stUp: 'online',
    replicas: ', replicas {0} of {1}', endpoints: ', endpoints reachable {0} of {1}', role: 'role: {0}', notSeen: 'not seen yet', ago: '{0} ago',
    frameOf: 'frame {0} of {1}', noFrames: 'no frames in this range', frameIs: 'frame = {0}',
    liveMode: '● live', demo: 'demo', lost: 'no connection to the server', paused: 'paused', history: 'history',
    loading: 'loading…', historyFailed: 'failed to load history', error: 'error: {0}',
  },
  ru: {
    callmap: 'карта вызовов', chart: 'чарт', window: 'окно', until: 'до',
    live: 'вживую', m15: '15 мин', h1: '1 ч', h6: '6 ч', h24: '24 ч', d7: '7 суток',
    graphAria: 'Граф сервисов и хранилищ', frameAria: 'Кадр', speedAria: 'Скорость',
    lgOk: 'вызов сервиса', lgStore: 'обращение к хранилищу', lgFail: 'отказ (держится до успешного вызова)',
    lgCut: 'вызываемый узел не в сети', cutNote: '{0} не в сети: вызовы не измеряются',
    lgSlow: 'медленнее порога', lgIdle: 'давно не вызывали', lgDeclared: 'объявлено, ещё не видели',
    lgThick: 'толщина и число = вызовов за кадр',
    frameBack: '◀ кадр', frameFwd: 'кадр ▶', pause: 'Пауза', play: 'Пуск', zoom: 'Подробно ±5 мин', goLive: 'Вживую',
    node: 'Узел', unselect: 'снять выделение', nodes: 'Узлы', events: 'События',
    uS: ' с', uMin: ' мин', uH: ' ч', uD: ' д',
    external: 'внешний', offline: 'офлайн', online: 'онлайн', partial: 'частично', noData: 'нет данных',
    failures: 'отказов {0}', failuresOf: 'отказов {0} из {1}', firstCall: 'первый вызов',
    noEvents: 'Отказов и изменений состояния пока нет.', gap: 'перед этим кадром {0} без кадров',
    stExt: 'внешний, не пробуется', stUnknown: 'нет данных', stDown: 'офлайн', stDegraded: 'работает частично', stUp: 'онлайн',
    replicas: ', реплик {0} из {1}', endpoints: ', адресов доступно {0} из {1}', role: 'роль: {0}', notSeen: 'ещё не видели', ago: '{0} назад',
    frameOf: 'кадр {0} из {1}', noFrames: 'нет кадров за этот промежуток', frameIs: 'кадр = {0}',
    liveMode: '● вживую', demo: 'демо', lost: 'нет связи с сервером', paused: 'пауза', history: 'история',
    loading: 'загрузка…', historyFailed: 'не удалось загрузить историю', error: 'ошибка: {0}',
  },
};
let LANG = I18N.en;
function t(key, ...args) {
  let s = LANG[key] !== undefined ? LANG[key] : I18N.en[key] !== undefined ? I18N.en[key] : key;
  args.forEach((v, i) => { s = s.replace('{' + i + '}', v); });
  return s;
}
function setLang(code) {
  LANG = I18N[code] || I18N.en;
  document.documentElement.lang = I18N[code] ? code : 'en';
  document.querySelectorAll('[data-t]').forEach(e => { e.textContent = t(e.dataset.t); });
  document.querySelectorAll('[data-t-aria]').forEach(e => { e.setAttribute('aria-label', t(e.dataset.tAria)); });
}
