# Printstudio-agent

De agent verbindt de 3D-printers in je eigen netwerk met Printstudio. Is een bestelling betaald, dan
geeft Printstudio elk stuk aan een vrije printer met de juiste kleur filament. De agent stuurt het
printbestand naar die printer, start de print en meldt Printstudio wanneer hij klaar is.

De agent belt zelf naar Printstudio, via HTTPS. Je hoeft dus geen poort open te zetten. De
toegangscodes van je printers blijven op dit apparaat.

## Printers

Op dit moment werkt de agent met printers van Bambu Lab, in LAN-modus. Zet op de printer, onder
Instellingen › Netwerk, deze twee aan:

- **LAN-only**;
- **Developer Mode**. Zonder Developer Mode weigert recente firmware commando's van andere software
  dan Bambu Studio. De agent ziet de printer en zijn spoelen dan wel, maar kan geen print starten.
  Op zijn pagina staat bij elke printer of Developer Mode aan of uit staat. Staat er "onbekend", dan geeft
  de printer het niet door; printen kan dan gewoon werken.

Laat ook een **USB-stick** in de printer zitten (FAT32 of exFAT), of bij de A1, P1 en X1 een microSD-kaart.
De agent zet het printbestand daarop. Bambu Studio gebruikt bij nieuwere printers het interne geheugen,
maar dat is voor andere software niet bereikbaar.

Onder Instellingen › Netwerk staan ook het IP-adres en de toegangscode van de printer. Het serienummer
staat onder Instellingen › Apparaat.

## Koppelen

1. Open in Printstudio de pagina **Printers** en kies **Agent koppelen**. Geef de agent een naam, zoals
   de plek waar de printers staan. Printstudio toont een code van acht tekens, die tien minuten geldig is.
2. Open de agent in Home Assistant, via **Printstudio** in de zijbalk. Vul de code in en kies
   **Koppelen**.
3. Voeg je printers toe. De agent toont de printers die hij in het netwerk ziet: kies **Toevoegen** en
   vul de toegangscode in. Ziet hij een printer niet, vul dan zelf het IP-adres en het serienummer in.
4. In Printstudio staat de printer nu onder de agent. Kies daar zijn profiel en zet hem aan. Is de
   plaat leeg, kies dan **Plaat leeg**: pas dan krijgt de printer werk.

Heb je printers op meer plekken, installeer dan op elke plek een agent en koppel elk met een eigen
code.

## Na een print

Is een print klaar, dan meldt de agent dat aan Printstudio. De printer krijgt pas weer werk als je in
Printstudio **Plaat leeg** kiest. Mislukt een print, of stop je hem op de printer, dan gaat het stuk in
Printstudio terug naar de wachtrij.

## Zonder Home Assistant

Dezelfde agent draait ook los, met Docker:

```bash
docker run -d --name printstudio-agent --network host -v printstudio-agent:/data \
  ghcr.io/commercus/printstudio-agent:0.3.0
```

Zijn pagina staat dan op `http://127.0.0.1:8099`, alleen op die computer zelf. Wil je hem vanaf een
andere computer openen, zet dan `PRINTSTUDIO_AGENT_LISTEN=:8099`. Iedereen in je netwerk kan de pagina
dan openen.
