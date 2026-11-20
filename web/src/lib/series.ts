/** A modelled series' page in the web UI, by its key in the learned models. */
export const seriesLink = (key: string) => `/metricml/series?key=${encodeURIComponent(key)}`
