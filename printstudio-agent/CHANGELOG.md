# Wijzigingen

## 0.3.0

- Toont per printer of Developer Mode aan of uit staat, en meldt dat aan Printstudio. Niet elke printer
  geeft het door: de P1-serie bijvoorbeeld niet. Dan staat er "onbekend".

## 0.2.1

- Zegt het duidelijk als de printer het printbestand niet kan opslaan omdat er geen USB-stick in zit, in
  plaats van `553 "Could not create file."`.
- Zegt het duidelijk als de printer opdrachten weigert omdat Developer Mode uit staat.
- Werkt ook met een nieuwe, lege USB-stick bij printers die het bestand in de map `cache` willen.

## 0.2.0

- Meldt per spoel welke nozzle hij voedt. Printstudio heeft dat nodig om in meer kleuren te printen op
  een printer met twee nozzles, zoals de X2D.
- Een externe spoel op een printer met twee nozzles wordt nu met de juiste nozzle geprint.

## 0.1.0

- Eerste versie: koppelen met Printstudio, Bambu Lab-printers in LAN-modus (status, AMS-spoelen,
  printen en stoppen), en printers vinden in het netwerk.
